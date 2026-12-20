#Requires -RunAsAdministrator
<#
.SYNOPSIS
Enables Windows OpenSSH Server for loopback panel access through an SSH tunnel.

.DESCRIPTION
Idempotently installs the OpenSSH.Server Windows capability, starts sshd and
restricts inbound TCP 22 to the given remote addresses (Tailscale CGNAT range
and the local LAN by default). The panels themselves stay bound to 127.0.0.1.
#>
[CmdletBinding()]
param(
    [string[]]$AllowedRemoteAddress = @('100.64.0.0/10', '192.168.1.0/24')
)

$ErrorActionPreference = 'Stop'

$sshdExe = Join-Path $env:SystemRoot 'System32\OpenSSH\sshd.exe'
if (-not (Test-Path -LiteralPath $sshdExe)) {
    Write-Host 'Installing Windows capability OpenSSH.Server...'
    $cap = Get-WindowsCapability -Online -Name 'OpenSSH.Server*' | Select-Object -First 1
    if (-not $cap) {
        throw 'OpenSSH.Server capability not found on this Windows image.'
    }
    if ($cap.State -ne 'Installed') {
        $res = Add-WindowsCapability -Online -Name $cap.Name
        if ($res.RestartNeeded) {
            Write-Host 'Note: a reboot may be required to finish installing OpenSSH Server.'
        }
    }
}
if (-not (Test-Path -LiteralPath $sshdExe)) {
    throw 'sshd.exe is still missing. Enable "OpenSSH Server" in Optional Features manually, then re-run this script.'
}

Set-Service -Name sshd -StartupType Automatic
if ((Get-Service -Name sshd).Status -ne 'Running') {
    Start-Service -Name sshd
}

$ruleName = 'OpenSSH-Server-In-TCP'
$existing = Get-NetFirewallRule -Name $ruleName -ErrorAction SilentlyContinue
if ($existing) {
    Set-NetFirewallRule -Name $ruleName -Enabled True -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 -RemoteAddress $AllowedRemoteAddress -Profile Any
} else {
    New-NetFirewallRule -Name $ruleName -DisplayName 'OpenSSH Server (sshd)' -Enabled True -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 -RemoteAddress $AllowedRemoteAddress -Profile Any | Out-Null
}

$cfg = Join-Path $env:ProgramData 'ssh\sshd_config'
if (Test-Path -LiteralPath $cfg) {
    $bad = Select-String -LiteralPath $cfg -Pattern '^\s*AllowTcpForwarding\s+no\b' -ErrorAction SilentlyContinue
    if ($bad) {
        Write-Warning "sshd_config contains 'AllowTcpForwarding no' in $cfg; set it to yes and restart sshd."
    }
} else {
    Write-Warning "sshd_config not found at $cfg; default OpenSSH settings allow TCP forwarding."
}

Write-Host ''
Write-Host 'OpenSSH Server is running.'
Write-Host ('Allowed SSH sources: ' + ($AllowedRemoteAddress -join ', '))
try {
    $tsExe = Join-Path $env:ProgramFiles 'Tailscale\tailscale.exe'
    $ts = & $tsExe ip -4 2>$null | Select-Object -First 1
    if ($ts) { Write-Host ('Tailscale IPv4: ' + $ts) }
} catch {}
$lan = Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue |
    Where-Object { $_.IPAddress -notlike '127.*' -and $_.IPAddress -notlike '169.254.*' -and $_.PrefixOrigin -ne 'WellKnown' } |
    Select-Object -ExpandProperty IPAddress -Unique
if ($lan) { Write-Host ('Local IPv4: ' + ($lan -join ', ')) }

Write-Host ''
Write-Host 'On the other computer run (replace HOST with the IP shown above):'
Write-Host ('  ssh -N -o ExitOnForwardFailure=yes -o ServerAliveInterval=30 -L 127.0.0.1:18095:127.0.0.1:18095 -L 127.0.0.1:18096:127.0.0.1:18096 ' + $env:USERNAME + '@HOST')
Write-Host 'Then open http://127.0.0.1:18095/ and http://127.0.0.1:18096/ on that computer.'
