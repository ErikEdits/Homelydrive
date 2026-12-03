# Dienste anbinden: Backups, Bots, Container

Andere Geräte und Programme können ihre Daten in Homelydrive speichern und von dort abrufen. Dazu gehören zum Beispiel ein Discord-Bot, der jede Nacht ein Backup schickt, ein Raspberry Pi mit Docker-Containern, Proxmox oder Home Assistant. So kann ein Gerät mit wenig Speicher alles auf dem Homelydrive-Server ablegen.

Jeder Dienst bekommt einen **eigenen Zugang** und sieht nur **seinen eigenen Ordner** im Bereich **„Dienste“**. Admins sehen diesen Bereich in Homelydrive wie jede andere geteilte Ablage, mit allen Dateien der Dienste.

Die Dienste verbinden sich über zwei verbreitete Schnittstellen:

- **WebDAV**: Eine Datei hochladen ist ein einziger HTTP-Aufruf. Viele Programme können WebDAV direkt.
- **S3**: der Speicher-Standard von Amazon. Fast alle Backup-Programme können S3, große Dateien werden in Teilen übertragen.

Beides läuft auf einem **eigenen Port (8421)**, der nur Dienst-Zugänge kennt. Die Weboberfläche und die Anmeldung der Benutzer sind dort nicht erreichbar. Deshalb ist das der Port, den man über einen Cloudflare-Tunnel ins Internet stellen kann.

## 1. Zugang anlegen

1. Server-Fenster öffnen, Reiter **Dienste**, **Neuer Dienst**.
2. Einen Namen vergeben, zum Beispiel „Discord-Bot“ oder „Proxmox“. Der Name wird auch der Name des Ordners (`Dienste/Discord-Bot`).
3. Rechte wählen:
   - **Lesen und schreiben** für alles, was Daten ablegt.
   - **Nur lesen** für Dienste, die nur abrufen, zum Beispiel ein Mediaplayer.
4. Das Fenster **Zugangsdaten** zeigt den **Zugangsschlüssel** (Access Key, beginnt mit `HD`) und das **Geheimnis** (Secret Key). Darunter stehen fertige Beispiele zum Kopieren, passend zur gewählten Adresse.

Tipp: Für jedes Programm einen eigenen Zugang anlegen. Gerät ein Geheimnis in falsche Hände, erzeugst du dort ein **neues Geheimnis** oder löschst den Zugang. Die anderen Dienste laufen weiter. Beim Löschen eines Zugangs bleibt sein Ordner mit allen Dateien erhalten.

## 2. Adresse wählen

| Wo steht das Gerät mit dem Dienst? | Adresse |
|---|---|
| Hat Tailscale (egal wo) | `http://<server-name>:8421` oder `http://100.x.y.z:8421` (steht im Reiter *Dienste*) |
| Im selben WLAN/LAN, ohne Tailscale | Im Reiter *Dienste* **„Auch im Heimnetz erreichbar“** einschalten, dann `http://192.168.x.y:8421` |
| Irgendwo im Internet, ohne Tailscale | Cloudflare-Tunnel einrichten (Abschnitt 3), dann `https://homelydrive.deine-domain.de` |
| Auf dem Server-PC selbst | `http://localhost:8421` |

Gut zu wissen:

- **Über Tailscale und Cloudflare** ist die Verbindung verschlüsselt.
- **Im Heimnetz ohne Tailscale** ist sie es nicht. S3 schickt das Geheimnis dabei nie mit, WebDAV schon. Im Heimnetz ist S3 deshalb die bessere Wahl.
- **Windows-Firewall:** Der Windows-Installer legt eine Regel an, damit andere Geräte den Server erreichen.
- **Linux mit Firewall** (z. B. ufw): Port 8421 freigeben: `sudo ufw allow 8421/tcp`.

## 3. Über das Internet mit einem Cloudflare-Tunnel

Ein Cloudflare-Tunnel macht den Dienste-Port unter einer eigenen Adresse mit HTTPS erreichbar. Am Router muss dafür kein Port geöffnet werden. Du brauchst ein kostenloses Cloudflare-Konto und eine Domain, die bei Cloudflare verwaltet wird.

1. `cloudflared` **auf dem Server-PC** installieren:
   - Windows: `winget install --id Cloudflare.cloudflared`
   - Linux: Paket von Cloudflare
2. Im Cloudflare-Dashboard unter **Zero Trust → Networks → Tunnels** einen Tunnel anlegen und den angezeigten Befehl zum Installieren des Connectors auf dem Server-PC ausführen.
3. Beim Tunnel einen **Public Hostname** anlegen:
   - Subdomain zum Beispiel `homelydrive`
   - Typ **HTTP**
   - URL **`localhost:8421`**
4. Im Reiter *Dienste* bei den Zugangsdaten unter **Adresse** „Eigene Adresse“ wählen und `https://homelydrive.deine-domain.de` eintragen. Die Beispiele passen sich an.

**Wichtig:** Den Tunnel nur auf Port **8421** zeigen lassen, nie auf 8420. Auf 8420 laufen die Weboberfläche und die Anmeldung, die sollen nur über Tailscale erreichbar bleiben.

Läuft `cloudflared` nicht auf dem Server-PC, sondern auf einem anderen Gerät im Heimnetz, muss „Auch im Heimnetz erreichbar“ eingeschaltet sein. Die URL im Tunnel ist dann `192.168.x.y:8421`. Am besten läuft `cloudflared` aber auf dem Server-PC: Dann sieht Homelydrive die echte Adresse jedes Aufrufers und sperrt nach Fehlversuchen nur diesen, nicht gleich alle.

**Grenzen von Cloudflare (kostenloser Plan):**

- Eine einzelne Anfrage darf höchstens **100 MB** groß sein. Ein einzelner WebDAV-Upload über 100 MB scheitert deshalb über Cloudflare.
- Große Dateien über Cloudflare daher per **S3** schicken: S3-Programme teilen sie von selbst in kleinere Teile auf (rclone, boto3, restic, Kopia …).
- Im Heimnetz und über Tailscale gibt es diese Grenze nicht.

**Zum Ausprobieren ohne eigene Domain:** `cloudflared tunnel --url http://localhost:8421` startet einen vorübergehenden Tunnel mit einer zufälligen Adresse `https://….trycloudflare.com`. Die Adresse ändert sich bei jedem Start, also nur zum Testen.

## 4. Beispiele

In den Beispielen steht `https://homelydrive.deine-domain.de` für deine Adresse, `HDXXXXXXXXXXXXXXXXXX` für den Zugangsschlüssel und `GEHEIMNIS` für das Geheimnis.

### Datei hochladen und abrufen mit curl

```sh
# hochladen
curl -T backup.zip -u HDXXXXXXXXXXXXXXXXXX:GEHEIMNIS https://homelydrive.deine-domain.de/dav/backup.zip
# Ordner anlegen
curl -X MKCOL -u HDXXXXXXXXXXXXXXXXXX:GEHEIMNIS https://homelydrive.deine-domain.de/dav/2026
# abrufen
curl -u HDXXXXXXXXXXXXXXXXXX:GEHEIMNIS -o backup.zip https://homelydrive.deine-domain.de/dav/backup.zip
# löschen (landet im Papierkorb)
curl -X DELETE -u HDXXXXXXXXXXXXXXXXXX:GEHEIMNIS https://homelydrive.deine-domain.de/dav/backup.zip
```

### Discord-Bot (Python): Backup nach Zeitplan

Mit `requests` über WebDAV, ohne weitere Bibliothek:

```python
import asyncio, datetime, os
import requests
from discord.ext import tasks

HD = "https://homelydrive.deine-domain.de/dav"
AUTH = ("HDXXXXXXXXXXXXXXXXXX", "GEHEIMNIS")   # besser aus Umgebungsvariablen lesen

def upload(path):
    name = datetime.date.today().isoformat() + "-" + os.path.basename(path)
    with open(path, "rb") as f:
        requests.put(f"{HD}/{name}", data=f, auth=AUTH, timeout=600).raise_for_status()

def download(name, path):
    r = requests.get(f"{HD}/{name}", auth=AUTH, timeout=600)
    r.raise_for_status()
    with open(path, "wb") as f:
        f.write(r.content)

@tasks.loop(hours=24)
async def daily_backup():
    await asyncio.to_thread(upload, "bot.db")

# im on_ready: daily_backup.start()
```

Oder mit `boto3` über S3. Das ist besser für große Dateien, weil boto3 sie automatisch in Teilen schickt:

```python
import boto3
from botocore.config import Config

s3 = boto3.client("s3",
    endpoint_url="https://homelydrive.deine-domain.de",
    aws_access_key_id="HDXXXXXXXXXXXXXXXXXX", aws_secret_access_key="GEHEIMNIS",
    region_name="us-east-1", config=Config(s3={"addressing_style": "path"}))

s3.create_bucket(Bucket="backups")                  # legt den Ordner Dienste/Discord-Bot/backups an
s3.upload_file("bot.db", "backups", "2026/bot.db")
s3.download_file("backups", "2026/bot.db", "bot.db")
link = s3.generate_presigned_url("get_object", Params={"Bucket": "backups", "Key": "2026/bot.db"}, ExpiresIn=3600)
```

Ein Bot mit JavaScript (Node.js 18+) braucht nur `fetch`:

```js
const auth = "Basic " + Buffer.from("HDXXXXXXXXXXXXXXXXXX:GEHEIMNIS").toString("base64");
await fetch("https://homelydrive.deine-domain.de/dav/backup.zip", {
  method: "PUT", headers: { Authorization: auth }, body: fs.readFileSync("backup.zip"),
});
```

### rclone: abgleichen, als Laufwerk einbinden

[rclone](https://rclone.org) läuft auf Linux, Windows, macOS und dem Raspberry Pi. Es spricht mit Homelydrive über S3 oder WebDAV und kann den Ordner wie eine Festplatte einbinden. Programme ohne eigene WebDAV- oder S3-Unterstützung speichern dann einfach in diesen Ordner. Eintrag in `rclone.conf` (`rclone config file` zeigt, wo die Datei liegt):

```ini
[homelydrive]
type = s3
provider = Other
endpoint = https://homelydrive.deine-domain.de
access_key_id = HDXXXXXXXXXXXXXXXXXX
secret_access_key = GEHEIMNIS
force_path_style = true
```

```sh
rclone mkdir homelydrive:backups                        # Bucket = Ordner anlegen
rclone sync /srv/daten homelydrive:backups/daten        # abgleichen
rclone mount homelydrive:backups /mnt/homelydrive --vfs-cache-mode writes   # als Ordner einbinden
```

Unter Windows bindet `rclone mount homelydrive:backups X: --vfs-cache-mode writes` ein Laufwerk ein. Dafür muss [WinFsp](https://winfsp.dev) installiert sein.

Als WebDAV-Variante:

```ini
[homelydrive-webdav]
type = webdav
url = https://homelydrive.deine-domain.de/dav/
vendor = owncloud
user = HDXXXXXXXXXXXXXXXXXX
pass = <Ausgabe von: rclone obscure GEHEIMNIS>
```

`vendor = owncloud` sorgt dafür, dass die Änderungszeiten der Dateien erhalten bleiben.

### Docker-Container: Volume direkt aus Homelydrive

Mit dem Docker-Plugin von rclone wird ein Ordner in Homelydrive zu einem Docker-Volume. Das geht unter Linux und braucht FUSE: `sudo apt-get install fuse3`.

```sh
sudo mkdir -p /var/lib/docker-plugins/rclone/config /var/lib/docker-plugins/rclone/cache
docker plugin install rclone/docker-volume-rclone:amd64 args="-v" --alias rclone --grant-all-permissions

docker volume create medien -d rclone -o type=s3 -o path=medien \
  -o s3-provider=Other -o s3-endpoint=http://192.168.x.y:8421 \
  -o s3-access-key-id=HDXXXXXXXXXXXXXXXXXX -o s3-secret-access-key=GEHEIMNIS \
  -o s3-force-path-style=true -o allow-other=true -o vfs-cache-mode=full
```

Auf dem Raspberry Pi heißt das Plugin `rclone/docker-volume-rclone:arm64`. In einer `docker-compose.yml`:

```yaml
services:
  jellyfin:
    image: jellyfin/jellyfin
    volumes:
      - medien:/media
volumes:
  medien:
    driver: rclone
    driver_opts:
      type: s3
      path: medien                 # Bucket = Ordner Dienste/<Name>/medien
      s3_provider: Other
      s3_endpoint: http://192.168.x.y:8421
      s3_access_key_id: HDXXXXXXXXXXXXXXXXXX
      s3_secret_access_key: GEHEIMNIS
      s3_force_path_style: 'true'
      allow_other: 'true'
      vfs_cache_mode: full
```

Einfacher geht es ohne Plugin: Auf dem Gerät `rclone mount` als Dienst laufen lassen (siehe oben) und den Ordner in den Container geben, z. B. `- /mnt/homelydrive/medien:/media`.

### Backup-Programme

| Programm | So geht's |
|---|---|
| **restic** | `export AWS_ACCESS_KEY_ID=HD… AWS_SECRET_ACCESS_KEY=GEHEIMNIS` und dann `restic -r s3:https://homelydrive.deine-domain.de/restic init`. Im Heimnetz: `s3:http://192.168.x.y:8421/restic` |
| **Kopia** | `kopia repository create s3 --bucket=kopia --endpoint=homelydrive.deine-domain.de --access-key=HD… --secret-access-key=GEHEIMNIS`. Im Heimnetz: `--endpoint=192.168.x.y:8421 --disable-tls` |
| **Duplicati** | Ziel „S3 kompatibel“ (Server: eigene Adresse, Pfad-Stil) oder „WebDAV“ (Pfad `/dav/`) |
| **Proxmox VE** | Die Backups (vzdump) in einen Ordner schreiben, der mit `rclone mount` eingebunden ist. Diesen Ordner in Proxmox als Speicher vom Typ „Verzeichnis“ für Backups anlegen. |
| **Proxmox Backup Server** | Neuere Versionen (ab 4) können einen Datenspeicher auf S3 anlegen: Endpunkt = deine Adresse, Pfad-Stil einschalten. Ob deine Version das kann, steht in der Doku von Proxmox Backup Server. |
| **Home Assistant** | Neuere Versionen können Backups über die Integration **WebDAV** ablegen:<br>- Adresse `https://homelydrive.deine-domain.de/dav/` oder `http://…:8421/dav/`<br>- Benutzername = Zugangsschlüssel<br>- Passwort = Geheimnis |
| **Synology** | Hyper Backup: Ziel „S3 Storage“ mit benutzerdefinierter Server-Adresse oder „WebDAV“. Cloud Sync geht ebenso. |
| **Velero** (Kubernetes) | S3-Ziel mit `s3Url`, `s3ForcePathStyle: "true"`, `region: us-east-1` |

### Weitere Programme

- **Mit WebDAV oder S3 eingebaut:**
  - Nextcloud (Externe Speicher)
  - Joplin, Obsidian (Plugin „Remotely Save“), Zotero
  - Cyberduck, WinSCP
  - macOS Finder („Mit Server verbinden“), Linux-Dateimanager (`davs://homelydrive.deine-domain.de/dav/`)
  - Der Windows-Explorer kann WebDAV als Netzlaufwerk einbinden, ohne Zusatzeinstellung aber nur über HTTPS, also über den Cloudflare-Tunnel.
- **Über rclone mount** (Ordner einbinden), z. B. als Medien- oder Dokumentenordner:
  - Jellyfin, Plex, Immich (externe Bibliothek)
  - Paperless-ngx (Eingangs- und Exportordner)
  - Frigate- oder Kameraaufnahmen

**Datenbanken nie auf ein eingebundenes Netzlaufwerk legen** (PostgreSQL, MySQL, SQLite, die Datenbank von Immich oder Jellyfin): Netzlaufwerke sind dafür zu langsam und unzuverlässig. Die Datenbank bleibt lokal auf dem Gerät. In Homelydrive landen die großen Dateien (Medien, Dokumente) und die Backups der Datenbank.

## 5. Sicherheit

- **Eigener Ordner:** Jeder Zugang kommt nur an seinen Ordner, nicht an die Dateien der Benutzer und nicht an andere Dienste.
- **Schutz vor Raten:** Nach 10 falschen Anmeldungen in 10 Minuten wird die Adresse für 15 Minuten gesperrt.
- **Papierkorb:** Gelöschtes landet für die eingestellte Zeit (Standard 30 Tage) im Papierkorb des Bereichs „Dienste“. Selbst wenn jemand ein Geheimnis stiehlt und alles löscht, lässt es sich wiederherstellen.
- **Überblick:** Im Reiter *Dienste* steht bei jedem Zugang, wann und von welcher Adresse er zuletzt benutzt wurde.
- **Abschalten:** Den Haken „Dienste-Schnittstelle eingeschaltet“ entfernen, dann ist Port 8421 zu.

## 6. Technische Details

- **S3:** Nur Pfad-Stil (`https://host/bucket/key`), Region beliebig (z. B. `us-east-1`).
  - Signatur V4, auch mit signierten Datenstücken und Prüfsummen (CRC32, CRC32C, CRC64NVME, SHA-1, SHA-256), sowie V2.
  - Unterstützt werden:
    - Buckets anlegen, auflisten und löschen
    - Objekte hochladen (auch in Teilen), herunterladen (auch Bereiche), kopieren und löschen, auch mehrere auf einmal
    - Auflisten mit Präfix, Trennzeichen und Seiten (v1 und v2)
    - signierte Links
  - Nicht unterstützt: Versionierung, Object Lock, ACLs und Lifecycle-Regeln.
- **Buckets sind Ordner:** Ein Bucket ist ein Ordner im Ordner des Dienstes, ein Objekt-Schlüssel wie `2026/backup.zip` ist ein Pfad darin. Alles bleibt als normale Datei in Homelydrive sichtbar. Ordner, die per WebDAV oder in Homelydrive angelegt werden, erscheinen als Buckets.
- **Prüfsumme:** Der ETag eines per S3 hochgeladenen Objekts ist seine MD5-Prüfsumme (bei Teil-Uploads wie bei Amazon `…-Anzahl`).
- **Änderungszeit:** Die Zeit aus `x-amz-meta-mtime` (rclone) bzw. `X-OC-Mtime` (WebDAV) wird als Änderungszeit der Datei übernommen.
- **WebDAV:** Benutzername ist der Zugangsschlüssel, Passwort das Geheimnis, Adresse `…/dav/`.
- **Windows-Server:** Dateinamen mit `\ : * ? " < > |` kann ein Windows-Server nicht speichern und lehnt sie ab.
- **Port** und **Heimnetz** lassen sich im Reiter *Dienste* ändern. In `config.json` heißen sie `services_port`, `services_lan` und `services_off`.
