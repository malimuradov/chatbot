@echo off
setlocal
set "HOST=%~1"
if "%HOST%"=="" set "HOST=100.65.247.117"
set "SSHUSER=%~2"
if "%SSHUSER%"=="" set "SSHUSER=Maga"

echo Opening SSH tunnel to %SSHUSER%@%HOST% ...
echo Keep this window open. Press Ctrl+C to close the tunnel.
echo Then open on THIS computer:
echo   http://127.0.0.1:18095/  - service management
echo   http://127.0.0.1:18096/  - bridge admin panel (ADMIN_TOKEN required)
echo.

ssh -N -o ExitOnForwardFailure=yes -o ServerAliveInterval=30 -L 127.0.0.1:18095:127.0.0.1:18095 -L 127.0.0.1:18096:127.0.0.1:18096 %SSHUSER%@%HOST%
if errorlevel 1 (
  echo.
  echo SSH tunnel failed. Check the address, user name and that OpenSSH Server is running on the host.
  pause
)
