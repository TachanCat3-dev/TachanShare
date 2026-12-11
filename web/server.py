#!/usr/bin/env python3
import base64
import hashlib
import hmac
import http.client
import json
import os
import re
import secrets
import ssl
import threading
import time
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

_BASE_DIR = os.path.dirname(os.path.abspath(__file__))
_DEFAULT_CFG = "/opt/livekit/web/config.json"
if not os.path.exists(_DEFAULT_CFG):
    _DEFAULT_CFG = os.path.join(_BASE_DIR, "config.json")
CFG_PATH = os.environ.get("SHARE_CONFIG", _DEFAULT_CFG)
with open(CFG_PATH, "r", encoding="utf-8") as f:
    CFG = json.load(f)

ROOM_PASSWORD = CFG["room_password"]
DEFAULT_NODE = CFG.get("default_node", "kr")
NODES = CFG.get("nodes") or {
    "kr": {
        "label": "首尔",
        "short_label": "首尔",
        "ws_url": CFG["ws_url"],
        "api_key": CFG["api_key"],
        "api_secret": CFG["api_secret"],
        "max_bitrate": 10_000_000,
        "note": "",
    }
}

FAIL_WINDOW = 300
MAX_FAILS = 12
_fail_lock = threading.Lock()
fail_log = defaultdict(list)

_rooms_cache_lock = threading.Lock()
_rooms_cache = {"ts": 0.0, "data": {}}
ROOMS_CACHE_TTL = 1.8

_node_http_meta_lock = threading.Lock()
_node_http_locks = {}
_node_http_conns = {}
_ssl_ctx = ssl.create_default_context()


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def make_livekit_jwt(
    api_key: str,
    api_secret: str,
    identity: str,
    name: str,
    room: str,
    ttl: int = 21600,
    metadata: str = "",
    can_subscribe: bool = True,
) -> str:
    now = int(time.time())
    header = {"alg": "HS256", "typ": "JWT"}
    payload = {
        "iss": api_key,
        "sub": identity,
        "name": name,
        "nbf": now - 5,
        "exp": now + ttl,
        "jti": secrets.token_hex(8),
        "video": {
            "roomJoin": True,
            "room": room,
            "canPublish": True,
            "canSubscribe": can_subscribe,
            "canPublishData": True,
        },
    }
    if metadata:
        payload["metadata"] = metadata
    h_b64 = b64url(json.dumps(header, separators=(",", ":")).encode("utf-8"))
    p_b64 = b64url(json.dumps(payload, separators=(",", ":")).encode("utf-8"))
    signing_input = f"{h_b64}.{p_b64}".encode("ascii")
    sig = hmac.new(api_secret.encode("utf-8"), signing_input, hashlib.sha256).digest()
    return f"{h_b64}.{p_b64}.{b64url(sig)}"


def make_admin_jwt(api_key: str, api_secret: str, room: str = "") -> str:
    now = int(time.time())
    header = {"alg": "HS256", "typ": "JWT"}
    video_grant = {"roomList": True, "roomAdmin": True}
    if room:
        video_grant["room"] = room
    payload = {
        "iss": api_key,
        "sub": "room-locator",
        "nbf": now - 5,
        "exp": now + 60,
        "video": video_grant,
    }
    h_b64 = b64url(json.dumps(header, separators=(",", ":")).encode("utf-8"))
    p_b64 = b64url(json.dumps(payload, separators=(",", ":")).encode("utf-8"))
    signing_input = f"{h_b64}.{p_b64}".encode("ascii")
    sig = hmac.new(api_secret.encode("utf-8"), signing_input, hashlib.sha256).digest()
    return f"{h_b64}.{p_b64}.{b64url(sig)}"


def _count_human_participants(participants: list, fallback_p: int, fallback_pub: int) -> tuple:
    if not isinstance(participants, list) or not participants:
        return fallback_p, fallback_pub
    present_ids = {
        p.get("identity")
        for p in participants
        if isinstance(p, dict) and p.get("identity")
    }
    human_p = 0
    pub_owners = set()
    for p in participants:
        if not isinstance(p, dict):
            continue
        ident = p.get("identity") or ""
        owner = ""
        raw_meta = p.get("metadata") or ""
        if raw_meta:
            try:
                meta = json.loads(raw_meta)
                if isinstance(meta, dict):
                    o = meta.get("nativeOf")
                    if isinstance(o, str) and o.strip():
                        owner = o.strip()
            except Exception:
                pass
        is_bound_helper = bool(owner and owner in present_ids)
        if not is_bound_helper:
            human_p += 1
        tracks = p.get("tracks") or []
        if tracks:
            pub_owners.add(owner if is_bound_helper else ident)
    p_cnt = max(1, human_p)
    pub_cnt = len(pub_owners) if pub_owners else fallback_pub
    return p_cnt, pub_cnt


def _node_http_url(nid: str, info: dict) -> str:
    if info.get("http_url"):
        return info["http_url"].rstrip("/")
    ws = info.get("ws_url", "")
    if nid == DEFAULT_NODE or "127.0.0.1" in ws:
        return "http://127.0.0.1:7880"
    return ws.replace("wss://", "https://").replace("ws://", "http://").rstrip("/")


def _get_node_http_lock(nid: str) -> threading.Lock:
    with _node_http_meta_lock:
        lock = _node_http_locks.get(nid)
        if lock is None:
            lock = threading.Lock()
            _node_http_locks[nid] = lock
        return lock


def _query_one_node(nid: str, info: dict) -> dict:
    base = _node_http_url(nid, info)
    u = urlparse(base)
    host = u.hostname
    if not host:
        return {"ok": False, "rooms": {}}
    port = u.port or (443 if u.scheme == "https" else 80)
    base_path = u.path.rstrip("/")
    req_path = f"{base_path}/twirp/livekit.RoomService/ListRooms"
    tok = make_admin_jwt(info["api_key"], info["api_secret"])
    headers = {
        "Authorization": f"Bearer {tok}",
        "Content-Type": "application/json",
        "Connection": "keep-alive",
    }
    lock = _get_node_http_lock(nid)
    with lock:
        for attempt in range(2):
            conn = _node_http_conns.get(nid)
            if conn is None:
                conn = (
                    http.client.HTTPSConnection(host, port, timeout=1.8, context=_ssl_ctx)
                    if u.scheme == "https"
                    else http.client.HTTPConnection(host, port, timeout=1.8)
                )
                _node_http_conns[nid] = conn
            try:
                conn.request("POST", req_path, body=b"{}", headers=headers)
                resp = conn.getresponse()
                body = resp.read()
                if resp.status != 200:
                    raise RuntimeError(f"HTTP {resp.status}")
                raw = json.loads(body.decode("utf-8"))
                rooms = {}
                for r in raw.get("rooms") or []:
                    rname = r.get("name") or ""
                    if not rname:
                        continue
                    p_cnt = int(r.get("numParticipants") or r.get("num_participants") or 0)
                    pub_cnt = int(r.get("numPublishers") or r.get("num_publishers") or 0)
                    rooms[rname] = {"participants": p_cnt, "publishers": pub_cnt}

                # Exclude bound nativeOf helper participants so channel counts reflect real humans
                lp_path = f"{base_path}/twirp/livekit.RoomService/ListParticipants"
                for rname, rstat in list(rooms.items()):
                    if rstat["publishers"] <= 0 or rstat["participants"] < 2:
                        continue
                    try:
                        lp_tok = make_admin_jwt(info["api_key"], info["api_secret"], room=rname)
                        lp_headers = {
                            "Authorization": f"Bearer {lp_tok}",
                            "Content-Type": "application/json",
                            "Connection": "keep-alive",
                        }
                        lp_body = json.dumps({"room": rname}).encode("utf-8")
                        conn.request("POST", lp_path, body=lp_body, headers=lp_headers)
                        lp_resp = conn.getresponse()
                        lp_raw = lp_resp.read()
                        if lp_resp.status == 200:
                            lp_data = json.loads(lp_raw.decode("utf-8"))
                            hp, hpub = _count_human_participants(
                                lp_data.get("participants") or [],
                                rstat["participants"],
                                rstat["publishers"],
                            )
                            rooms[rname] = {"participants": hp, "publishers": hpub}
                    except Exception:
                        old = _node_http_conns.pop(nid, None)
                        if old is not None:
                            try:
                                old.close()
                            except Exception:
                                pass
                        break
                return {"ok": True, "rooms": rooms}
            except Exception:
                old = _node_http_conns.pop(nid, None)
                if old is not None:
                    try:
                        old.close()
                    except Exception:
                        pass
                if attempt == 0:
                    continue
                return {"ok": False, "rooms": {}}


def query_all_nodes_rooms(force_refresh: bool = False) -> dict:
    now = time.time()
    with _rooms_cache_lock:
        min_age = 0.25 if force_refresh else ROOMS_CACHE_TTL
        if (now - _rooms_cache["ts"]) < min_age and _rooms_cache["data"]:
            return _rooms_cache["data"]

    res = {}
    with ThreadPoolExecutor(max_workers=max(1, len(NODES))) as pool:
        futs = {pool.submit(_query_one_node, nid, info): nid for nid, info in NODES.items()}
        for fut in as_completed(futs):
            nid = futs[fut]
            try:
                res[nid] = fut.result()
            except Exception:
                res[nid] = {"ok": False, "rooms": {}}

    with _rooms_cache_lock:
        _rooms_cache["ts"] = time.time()
        _rooms_cache["data"] = res
    return res


def locate_room(room: str, preferred_node: str = "", force_refresh: bool = False):
    snapshot = query_all_nodes_rooms(force_refresh=force_refresh)
    node_stats = {}
    best_node = None
    best_score = (-1, -1, -1)

    for nid, info in NODES.items():
        snap = snapshot.get(nid) or {"ok": False, "rooms": {}}
        rstat = (snap.get("rooms") or {}).get(room) or {"participants": 0, "publishers": 0}
        p_cnt = int(rstat.get("participants") or 0)
        pub_cnt = int(rstat.get("publishers") or 0)
        node_stats[nid] = {
            "participants": p_cnt,
            "publishers": pub_cnt,
            "ok": bool(snap.get("ok")),
            "label": info.get("short_label") or info.get("label") or nid,
        }
        if p_cnt > 0:
            pref_tie = 1 if nid == preferred_node else 0
            score = (pub_cnt, p_cnt, pref_tie)
            if score > best_score:
                best_score = score
                best_node = nid

    return best_node, node_stats


def list_all_active_rooms(force_refresh: bool = False) -> dict:
    snapshot = query_all_nodes_rooms(force_refresh=force_refresh)
    node_summary = {}
    room_candidates = {}

    for nid, info in NODES.items():
        snap = snapshot.get(nid) or {"ok": False, "rooms": {}}
        rooms_map = snap.get("rooms") or {}
        label = info.get("short_label") or info.get("label") or nid
        active_cnt = 0
        total_p = 0
        total_pub = 0
        room_list = []
        for rname, rstat in rooms_map.items():
            p_cnt = int((rstat or {}).get("participants") or 0)
            pub_cnt = int((rstat or {}).get("publishers") or 0)
            if p_cnt <= 0:
                continue
            active_cnt += 1
            total_p += p_cnt
            total_pub += pub_cnt
            room_list.append({"room": rname, "participants": p_cnt, "publishers": pub_cnt})
            score = (pub_cnt, p_cnt, 1 if nid == DEFAULT_NODE else 0)
            prev = room_candidates.get(rname)
            if not prev or score > prev["score"]:
                room_candidates[rname] = {
                    "score": score,
                    "room": rname,
                    "node": nid,
                    "nodeLabel": label,
                    "participants": p_cnt,
                    "publishers": pub_cnt,
                }
        room_list.sort(key=lambda x: (-x["publishers"], -x["participants"], x["room"]))
        node_summary[nid] = {
            "ok": bool(snap.get("ok")),
            "label": label,
            "rooms": active_cnt,
            "participants": total_p,
            "publishers": total_pub,
            "roomList": room_list,
        }

    rooms = [
        {
            "room": item["room"],
            "node": item["node"],
            "nodeLabel": item["nodeLabel"],
            "participants": item["participants"],
            "publishers": item["publishers"],
        }
        for item in room_candidates.values()
    ]
    rooms.sort(key=lambda x: (-x["publishers"], -x["participants"], x["room"]))
    return {"defaultNode": DEFAULT_NODE, "nodes": node_summary, "rooms": rooms}


INDEX_HTML_PATH = os.environ.get(
    "SHARE_INDEX_HTML",
    os.path.join(_BASE_DIR, "static", "index.html"),
)
CLIENT_EXE_PATH = os.environ.get(
    "SHARE_CLIENT_EXE",
    os.path.join(os.path.dirname(INDEX_HTML_PATH), "downloads", "TachanShare.exe"),
)
_ui_ver_cache_lock = threading.Lock()
_ui_ver_cache = {"mtime": 0.0, "ver": ""}
_client_ver_lock = threading.Lock()
_client_ver_cache = {"mtime": 0.0, "size": -1, "sha256": ""}


def get_client_release_info() -> dict:
    try:
        st = os.stat(CLIENT_EXE_PATH)
        if st.st_size <= 0:
            return {"available": False}
        with _client_ver_lock:
            if st.st_mtime != _client_ver_cache["mtime"] or st.st_size != _client_ver_cache["size"]:
                h = hashlib.sha256()
                with open(CLIENT_EXE_PATH, "rb") as f:
                    for chunk in iter(lambda: f.read(65536), b""):
                        h.update(chunk)
                _client_ver_cache["sha256"] = h.hexdigest()
                _client_ver_cache["mtime"] = st.st_mtime
                _client_ver_cache["size"] = st.st_size
            sha = _client_ver_cache["sha256"]
        return {
            "available": True,
            "sha256": sha,
            "shortHash": sha[:8],
            "size": st.st_size,
            "mtime": int(st.st_mtime),
            "url": "/downloads/TachanShare.exe",
        }
    except OSError:
        return {"available": False}


def get_ui_version() -> str:
    try:
        st = os.stat(INDEX_HTML_PATH)
        with _ui_ver_cache_lock:
            if st.st_mtime != _ui_ver_cache["mtime"]:
                raw = open(INDEX_HTML_PATH, "r", encoding="utf-8", errors="ignore").read(262144)
                m = re.search(r'PAGE_UI_VERSION\s*=\s*"([^"]+)"', raw)
                _ui_ver_cache["ver"] = m.group(1) if m else str(int(st.st_mtime))
                _ui_ver_cache["mtime"] = st.st_mtime
            return _ui_ver_cache["ver"]
    except Exception:
        return ""


def clean_str(val: str, max_len: int = 32) -> str:
    s = re.sub(r"[\r\n\t\x00-\x1f]", "", str(val or "")).strip()
    return s[:max_len]


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def _send_json(self, code: int, obj: dict):
        body = json.dumps(obj, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)

    def _client_ip(self) -> str:
        return self.headers.get("X-Real-IP") or self.client_address[0]

    def _read_json_body(self):
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if length <= 0 or length > 4096:
                return None
            return json.loads(self.rfile.read(length).decode("utf-8"))
        except Exception:
            return None

    def _check_password(self, data: dict) -> bool:
        ip = self._client_ip()
        now = time.time()
        with _fail_lock:
            recent = [t for t in fail_log.get(ip, ()) if now - t < FAIL_WINDOW]
            if recent:
                fail_log[ip] = recent
            else:
                fail_log.pop(ip, None)
            if len(recent) >= MAX_FAILS:
                self._send_json(429, {"error": "密码错误次数过多，请 5 分钟后再试"})
                return False
            pw = str(data.get("password") or "")
            if not hmac.compare_digest(pw, ROOM_PASSWORD):
                fail_log[ip].append(now)
                if len(fail_log) > 2048:
                    stale = [k for k, ts in fail_log.items() if not any(now - t < FAIL_WINDOW for t in ts)]
                    for k in stale:
                        fail_log.pop(k, None)
                self._send_json(401, {"error": "访问密码错误"})
                return False
        return True

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/api/health":
            self._send_json(200, {"ok": True})
            return
        if path == "/api/client-version":
            self._send_json(200, get_client_release_info())
            return
        if path == "/api/nodes":
            items = []
            for nid, info in NODES.items():
                items.append({
                    "id": nid,
                    "label": info.get("label", nid),
                    "shortLabel": info.get("short_label", nid),
                    "maxBitrate": info.get("max_bitrate", 10_000_000),
                    "note": info.get("note", ""),
                })
            self._send_json(200, {"default": DEFAULT_NODE, "nodes": items})
            return
        self._send_json(404, {"error": "not found"})

    def do_POST(self):
        if self.path == "/api/room-status":
            data = self._read_json_body()
            if data is None:
                self._send_json(400, {"error": "invalid json"})
                return
            if not self._check_password(data):
                return
            room = clean_str(data.get("room") or "TeamA", 32)
            if not room:
                self._send_json(400, {"error": "房间名不能为空"})
                return
            active_node, node_stats = locate_room(room)
            self._send_json(200, {
                "room": room,
                "activeNode": active_node,
                "defaultNode": DEFAULT_NODE,
                "nodes": node_stats,
            })
            return

        if self.path == "/api/rooms":
            data = self._read_json_body()
            if data is None:
                self._send_json(400, {"error": "invalid json"})
                return
            if not self._check_password(data):
                return
            self._send_json(200, list_all_active_rooms(force_refresh=bool(data.get("force"))))
            return

        if self.path != "/api/token":
            self._send_json(404, {"error": "not found"})
            return

        data = self._read_json_body()
        if data is None:
            self._send_json(400, {"error": "invalid json"})
            return
        if not self._check_password(data):
            return

        room = clean_str(data.get("room") or "TeamA", 32)
        name = clean_str(data.get("name") or "Guest", 24)
        if not room or not name:
            self._send_json(400, {"error": "房间名和昵称不能为空"})
            return

        raw_node = clean_str(data.get("node") or "auto", 16).lower()
        force_node = bool(data.get("forceNode"))
        owner_id = clean_str(data.get("ownerIdentity") or "", 64)
        owner_client_id = clean_str(data.get("ownerClientId") or "", 64)

        if raw_node != "auto" and raw_node not in NODES:
            self._send_json(400, {"error": f"未知节点: {raw_node}"})
            return

        requested_node = raw_node
        final_node = DEFAULT_NODE if raw_node == "auto" else raw_node
        auto_routed = False

        # Auto-locate active room across nodes unless explicitly forced or bound to a browser owner
        if (raw_node == "auto") or (not force_node and not owner_id and not owner_client_id):
            best_node, node_stats = locate_room(room, preferred_node=final_node)
            if raw_node == "auto":
                if best_node:
                    final_node = best_node
                    auto_routed = True
            else:
                req_cnt = (node_stats.get(final_node) or {}).get("participants", 0)
                if req_cnt == 0 and best_node and best_node != final_node:
                    final_node = best_node
                    auto_routed = True

        node = NODES[final_node]
        meta_obj = {}
        if owner_id:
            meta_obj["nativeOf"] = owner_id
        if owner_client_id:
            meta_obj["ownerClientId"] = owner_client_id
        meta = json.dumps(meta_obj, separators=(",", ":")) if meta_obj else ""
        identity = f"{name}#{secrets.token_hex(2)}"
        token = make_livekit_jwt(
            node["api_key"],
            node["api_secret"],
            identity,
            name,
            room,
            metadata=meta,
            can_subscribe=(not owner_id and not owner_client_id),
        )
        self._send_json(200, {
            "token": token,
            "wsUrl": node["ws_url"],
            "room": room,
            "name": name,
            "identity": identity,
            "node": final_node,
            "requestedNode": requested_node,
            "autoRouted": auto_routed,
            "nodeLabel": node.get("label", final_node),
            "nodeShort": node.get("short_label", final_node),
            "maxBitrate": node.get("max_bitrate", 10_000_000),
            "uiVersion": get_ui_version(),
        })


if __name__ == "__main__":
    srv = ThreadingHTTPServer(("127.0.0.1", 7885), Handler)
    srv.serve_forever()
