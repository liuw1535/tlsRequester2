@echo off
setlocal EnableExtensions

set "ROOT_DIR=%~dp0"
set "BIN_DIR=%ROOT_DIR%bin"
set "GO_BUILD_FLAGS=-trimpath -buildvcs=false"
set "GO_LDFLAGS=-s -w"

if not exist "%BIN_DIR%" mkdir "%BIN_DIR%"

if "%GOCACHE%"=="" set "GOCACHE=%ROOT_DIR%.cache\go-build"
if "%GOMODCACHE%"=="" set "GOMODCACHE=%ROOT_DIR%.cache\go-mod"
if "%GOTMPDIR%"=="" set "GOTMPDIR=%ROOT_DIR%.cache\go-tmp"
if not exist "%GOCACHE%" mkdir "%GOCACHE%"
if not exist "%GOMODCACHE%" mkdir "%GOMODCACHE%"
if not exist "%GOTMPDIR%" mkdir "%GOTMPDIR%"

call :build linux amd64 linux_amd64 ""
if errorlevel 1 exit /b %errorlevel%

call :build windows amd64 windows_amd64 ".exe"
if errorlevel 1 exit /b %errorlevel%

call :build android arm64 android_arm64 ""
if errorlevel 1 exit /b %errorlevel%

echo ==^> done
dir "%BIN_DIR%\tls-requester-server_*" "%BIN_DIR%\tls-requester-cli_*"
exit /b 0

:build
set "GOOS=%~1"
set "GOARCH=%~2"
set "SUFFIX=%~3"
set "EXE=%~4"
set "CGO_ENABLED=0"

echo ==^> building %GOOS%/%GOARCH%

go build %GO_BUILD_FLAGS% -ldflags "%GO_LDFLAGS%" -o "%BIN_DIR%\tls-requester-server_%SUFFIX%%EXE%" "%ROOT_DIR%cmd\tls-requester-server"
if errorlevel 1 exit /b %errorlevel%

go build %GO_BUILD_FLAGS% -ldflags "%GO_LDFLAGS%" -o "%BIN_DIR%\tls-requester-cli_%SUFFIX%%EXE%" "%ROOT_DIR%cmd\tls-requester-cli"
if errorlevel 1 exit /b %errorlevel%

exit /b 0
