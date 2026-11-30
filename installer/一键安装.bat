@echo off
chcp 65001 >nul
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0install.ps1"
if errorlevel 1 (
  echo.
  echo 安装失败,请把上面的报错发给开发者
  pause
  exit /b 1
)
echo.
pause
