---
title: "VPN troubleshooting"
lang: en
product: vpn
labels: vpn, troubleshooting
---

# VPN troubleshooting

This guide covers the most common connection failures in the Aurora VPN app for desktop and mobile. Work through the checks in order; most failures are fixed by the first two steps.

## Before you start

- Update the Aurora VPN app to the latest version from the official store.
- Check that your subscription is active on the **Account → Subscription** page.
- Restart the device and the router, then try to connect again.
- Try a different network (for example, a mobile hotspot) to rule out a blocked port.

## Error 789 on Windows

Error 789 means the L2TP/IPsec tunnel could not be established. It usually happens when UDP port 500 or 4500 is blocked by the router or the provider firewall.

1. Open **Settings → Network & internet → VPN** and select the Aurora connection.
2. Open **Advanced options** and switch the tunnel type from L2TP/IPsec to IKEv2.
3. Save the profile, reconnect, and sign in again.
4. If the error persists, restart the IPsec service: open an administrator terminal and run `net stop policyagent` followed by `net start policyagent`.

If the router blocks UDP, connect through TCP 443 by enabling **Settings → Connection → TCP mode** in the app.

## Error 868 on macOS

Error 868 means the DNS name of the gateway could not be resolved. Check that the system date and time are set automatically, then flush DNS with `sudo dscacheutil -flushcache`. Disable any third-party firewall for a test, reconnect, and re-enable the firewall afterwards. If the error remains, remove the VPN profile in **System Settings → VPN** and add it again from the app.

## VPN keeps disconnecting on mobile

On Android, open **Settings → Apps → Aurora VPN → Battery** and choose **Unrestricted**. On iOS, enable **Settings → Aurora VPN → Background App Refresh**. Also disable "smart network switch" features that move traffic between Wi-Fi and mobile data, because they terminate the tunnel.

## Choosing a server

Use the nearest server for the best latency. If a specific server is overloaded, the app marks it with a yellow indicator; pick another server in the same country. Streaming services may require a dedicated streaming server, which is available on the Plus plan.

## When to contact support

Contact support if you see error 789 after switching to IKEv2 and TCP mode, if the app crashes on launch, or if your subscription is active but the app says it is not. Include the app version, operating system version, and the exact error code in your message. Do not send your password or payment details.
