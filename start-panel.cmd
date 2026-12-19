@echo off
setlocal
set "ROOT=%~dp0"
if "%ROOT:~-1%"=="\" set "ROOT=%ROOT:~0,-1%"
set "PANELEXE=%ROOT%\panel\panel.exe"
set "PANELDIR=%ROOT%\panel"
set "PANELURL=http://127.0.0.1:18095/"

if not exist "%PANELEXE%" (
  echo Не найден "%PANELEXE%".
  echo Соберите панель: cd panel ^&^& go build -o panel.exe .
  pause
  exit /b 1
)

powershell -NoProfile -ExecutionPolicy Bypass -Command "try { Invoke-WebRequest -UseBasicParsing -Uri 'http://127.0.0.1:18095/api/status' -TimeoutSec 1 | Out-Null; exit 0 } catch { exit 1 }"
if not errorlevel 1 goto open

echo Запускаю панель управления...
powershell -NoProfile -ExecutionPolicy Bypass -Command "Start-Process -FilePath '%PANELEXE%' -ArgumentList @('-root', '%ROOT%') -WorkingDirectory '%PANELDIR%' -WindowStyle Hidden"

powershell -NoProfile -ExecutionPolicy Bypass -Command "for ($i = 0; $i -lt 40; $i++) { try { Invoke-WebRequest -UseBasicParsing -Uri 'http://127.0.0.1:18095/api/status' -TimeoutSec 1 | Out-Null; exit 0 } catch { Start-Sleep -Milliseconds 250 } }; exit 1"
if errorlevel 1 (
  echo Не удалось запустить панель. Проверьте, что порт 18095 свободен.
  pause
  exit /b 1
)

:open
start "" "%PANELURL%"
exit /b 0
