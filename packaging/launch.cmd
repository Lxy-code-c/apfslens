@echo off
rem 按 CPU 架构挑一个 exe，并以管理员权限启动（读物理盘需要管理员，读 .dmg/.img 镜像不需要）
chcp 65001 >nul
setlocal
cd /d "%~dp0"

set "EXE="
if /i "%PROCESSOR_ARCHITECTURE%"=="ARM64" set "EXE=apfslens-arm64.exe"
if /i "%PROCESSOR_ARCHITECTURE%"=="AMD64" set "EXE=apfslens-x64.exe"
if /i "%PROCESSOR_ARCHITECTURE%"=="x86"   set "EXE=apfslens-x86.exe"
if not defined EXE set "EXE=apfslens-x64.exe"

if not exist "%EXE%" (
    echo [错误] 同目录下找不到 %EXE%
    echo 请把 zip 里的三个 exe 平铺解压到同一个目录（不要只解压一个）。
    pause
    exit /b 1
)

echo 启动 %EXE% ...
powershell -NoProfile -ExecutionPolicy Bypass -Command "Start-Process -FilePath '%EXE%' -Verb RunAs"
if errorlevel 1 (
    echo 提权被拒绝，改为普通权限启动（此时无法读物理盘，只能打开镜像文件）
    start "" "%EXE%"
)
