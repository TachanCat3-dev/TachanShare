@echo off
setlocal EnableDelayedExpansion

cd /d "%~dp0"

REM 1. Locate Visual Studio x64 environment via vswhere (works on VS 2022 / 2026 / Build Tools / GitHub Actions)
set "VCVARS="
set "VS_INSTALL="
set "VSWHERE=%ProgramFiles(x86)%\Microsoft Visual Studio\Installer\vswhere.exe"
if exist "%VSWHERE%" (
  for /f "usebackq delims=" %%I in (`"%VSWHERE%" -latest -products * -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath`) do (
    set "VS_INSTALL=%%I"
  )
)
if defined VS_INSTALL (
  if exist "%VS_INSTALL%\VC\Auxiliary\Build\vcvars64.bat" (
    set "VCVARS=%VS_INSTALL%\VC\Auxiliary\Build\vcvars64.bat"
  )
)
if not defined VCVARS (
  where cl >nul 2>&1
  if errorlevel 1 (
    echo [ERROR] Could not locate Visual Studio C++ x64 toolchain ^(vswhere/vcvars64.bat^).
    exit /b 1
  )
) else (
  call "%VCVARS%" >nul
  if errorlevel 1 (
    echo [ERROR] Failed to initialize MSVC x64 environment.
    exit /b 1
  )
)

REM 2. Locate CMake (PATH first, then VS bundled CMake)
set "CMAKE="
for /f "delims=" %%C in ('where cmake 2^>nul') do (
  if not defined CMAKE set "CMAKE=%%C"
)
if not defined CMAKE if defined VS_INSTALL (
  if exist "%VS_INSTALL%\Common7\IDE\CommonExtensions\Microsoft\CMake\CMake\bin\cmake.exe" (
    set "CMAKE=%VS_INSTALL%\Common7\IDE\CommonExtensions\Microsoft\CMake\CMake\bin\cmake.exe"
  )
)
if not defined CMAKE (
  echo [ERROR] CMake not found in PATH or Visual Studio installation.
  exit /b 1
)

set "THIRD_PARTY=%~dp0third_party"
set "OPUS_VER=1.5.2"
set "OPUS_SHA256=65c1d2f78b9f2fb20082c38cbe47c951ad5839345876e46941612ee87f9a7ce1"
set "OPUS_SRC=%THIRD_PARTY%\opus-%OPUS_VER%"
set "OPUS_BLD=%THIRD_PARTY%\opus-build"
set "OPUS_LIB=%OPUS_BLD%\Release\opus.lib"
set "OPUS_TGZ=%THIRD_PARTY%\opus-%OPUS_VER%.tar.gz"

REM 3. Fetch & verify libopus source if not already present
if not exist "%OPUS_SRC%\CMakeLists.txt" (
  if not exist "%THIRD_PARTY%" mkdir "%THIRD_PARTY%"
  echo [0/3] Downloading official libopus %OPUS_VER% ...
  curl -fL -o "%OPUS_TGZ%" "https://downloads.xiph.org/releases/opus/opus-%OPUS_VER%.tar.gz"
  if errorlevel 1 exit /b 1

  powershell -NoProfile -Command ^
    "$h = (Get-FileHash -Algorithm SHA256 '%OPUS_TGZ%').Hash.ToLower(); if ($h -ne '%OPUS_SHA256%') { Write-Error ('SHA256 mismatch: ' + $h); exit 1 }"
  if errorlevel 1 exit /b 1

  pushd "%THIRD_PARTY%"
  "%SystemRoot%\System32\tar.exe" -xzf "opus-%OPUS_VER%.tar.gz"
  set "TAR_ERR=!errorlevel!"
  popd
  if not "!TAR_ERR!"=="0" exit /b !TAR_ERR!
  del /f /q "%OPUS_TGZ%" >nul 2>&1
)

REM 4. Build static libopus with /MT static CRT
if not exist "%OPUS_LIB%" (
  echo [1/3] Building static libopus MT ...
  "%CMAKE%" -S "%OPUS_SRC%" -B "%OPUS_BLD%" -A x64 ^
    -DBUILD_SHARED_LIBS=OFF ^
    -DOPUS_BUILD_TESTING=OFF ^
    -DOPUS_BUILD_PROGRAMS=OFF ^
    -DOPUS_BUILD_SHARED_LIBRARY=OFF ^
    -DOPUS_STATIC_RUNTIME=ON ^
    -DCMAKE_MSVC_RUNTIME_LIBRARY=MultiThreaded
  if errorlevel 1 exit /b 1
  "%CMAKE%" --build "%OPUS_BLD%" --config Release --parallel
  if errorlevel 1 exit /b 1
)

REM 5. Build tachan_capture.dll (zero VC++ redist dependency via /MT)
echo [2/3] Building tachan_capture.dll ...
cl /nologo /std:c++20 /EHsc /O2 /MT /W3 /DUNICODE /D_UNICODE /DTACHAN_CAPTURE_EXPORTS /I"%OPUS_SRC%\include" /LD ^
  tachan_capture.cpp ^
  /Fe:tachan_capture.dll ^
  /link /OPT:REF /OPT:ICF ^
  "%OPUS_LIB%" ^
  d3d11.lib dxgi.lib mfplat.lib mfuuid.lib mf.lib strmiids.lib ^
  ole32.lib oleaut32.lib user32.lib windowsapp.lib avrt.lib winmm.lib
if errorlevel 1 exit /b 1

REM Copy DLL into parent client/ folder so Go can embed it with `-tags embed_native_dll`
copy /y tachan_capture.dll ..\tachan_capture.dll >nul
if errorlevel 1 exit /b 1

REM 6. Build standalone benchmark/test executable
echo [3/3] Building test_capture.exe ...
cl /nologo /std:c++20 /EHsc /O2 /MT /W3 /DUNICODE /D_UNICODE ^
  test_capture.cpp tachan_capture.lib ^
  /Fe:test_capture.exe ^
  /link user32.lib
if errorlevel 1 exit /b 1

echo Build OK! Copied tachan_capture.dll to client\tachan_capture.dll
dir tachan_capture.dll test_capture.exe
