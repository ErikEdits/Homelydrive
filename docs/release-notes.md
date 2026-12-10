## Welche Datei brauche ich? / Which file do I need?

| Datei / File | |
|---|---|
| `Homelydrive-Server-Setup-*.exe` | **Server** für Windows / for Windows |
| `Homelydrive-Setup-*.exe` | **PC-App** für Windows / for Windows |
| `install.sh` | **Server** auf Debian/Ubuntu/Raspberry Pi im Terminal installieren: `curl -fsSL https://github.com/ErikEdits/Homelydrive/releases/latest/download/install.sh \| sudo sh` |
| `homelydrive-server_*_amd64.deb` | **Server** für Debian, Ubuntu, Mint |
| `homelydrive-server_*_arm64.deb` | **Server** für Raspberry Pi (64 Bit) und ARM-Server |
| `homelydrive_*_amd64.deb` | **PC-App** für Debian, Ubuntu, Mint |
| `Homelydrive-Server-*-x86_64.AppImage` | **Server** für andere Linux-Systeme / other Linux systems |
| `Homelydrive-*-x86_64.AppImage` | **PC-App** für andere Linux-Systeme / other Linux systems |
| `Homelydrive-*.apk` | **Android-App** |
| `*-portable.zip`, `*.tar.gz` | Programme ohne Installer / programs without installer |

Docker: `ghcr.io/erikedits/homelydrive` · Anleitung / Guide: [docs/installation.md](https://github.com/ErikEdits/Homelydrive/blob/{{TAG}}/docs/installation.md)

Tailscale muss auf dem Server und allen Geräten laufen. / Tailscale must run on the server and on all devices.
