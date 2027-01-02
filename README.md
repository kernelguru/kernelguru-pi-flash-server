# Pi-Flash-Server

Schreibt Images übers Netzwerk auf SSD, SD-Karte oder USB-Laufwerk eines Raspberry Pi 5 (auch 500 und CM5) und sichert
Laufwerke als Image, ohne dass du etwas umstecken musst. Bedient wird er im Browser.

1. Image wählen und auf *Flashen* tippen.
2. Pi neu starten. Er lädt ein kleines Linux in den Arbeitsspeicher.
3. Ziellaufwerk auswählen und das Löschen bestätigen.
4. Der Pi schreibt, liest alles zur Kontrolle zurück und startet neu.

## Backup

Auf *Backup erstellen* tippen, den Pi neu starten, Laufwerk auswählen und einen Namen vergeben. Der Pi liest das Laufwerk,
komprimiert und schickt es an den Server. Das fertige `.img.gz` steht in der Liste, lässt sich laden und wieder flashen.

- Vom Laufwerk wird nur gelesen. Ein Backup erscheint erst in der Liste, wenn es vollständig ist und die Prüfsumme stimmt.
- Freier Platz hinter der letzten Partition fehlt im Image. Freier Platz innerhalb der Partitionen ist dabei, und damit
  auch Reste gelöschter Dateien. Ohne erkennbare Partitionstabelle wird das ganze Laufwerk gesichert.
- Zurückspielen geht auf jedes Laufwerk, das mindestens so groß ist wie das entpackte Image.
- Sind auf dem Server weniger als 1 GiB frei, bricht das Backup ab.
- Im Image steckt alles, auch Passwörter und Schlüssel, und es ist nicht verschlüsselt.

## Startlaufwerk

*Auslesen* tippen und den Pi neu starten. Er holt das kleine Linux, und die Seite zeigt die eingestellte Reihenfolge, die
angeschlossenen Laufwerke und wovon er normal startet. Dann wählst du, ob sich etwas ändern soll. Der letzte Stand bleibt auf
der Seite stehen.

Wovon er normal startet, rechnet der Server aus: das erste Laufwerk der Reihenfolge, das eine FAT-Partition mit `config.txt`
oder `autoboot.txt` hat. Ob das System darauf heil ist, weiß er nicht. Die Laufwerke werden nur gelesen.

**Einmal davon starten:** Der Pi startet einmal vom gewählten Laufwerk, geschrieben wird nichts. Nötig ist ein Bootloader ab
dem 14.01.2025. Dasselbe macht nach dem Flashen der Haken *Danach einmal von diesem Laufwerk starten*.

**Dauerhaft ändern:** Nach der Bestätigung im Browser aktualisiert sich der Pi auf dem
offiziellen Weg übers Netzwerk (`pieeprom.upd`). Danach startet er noch einmal das kleine Linux, und der Server prüft, ob die
neue Reihenfolge gilt.

- Geändert wird nur `BOOT_ORDER`, und das Netzwerk bleibt immer vorn. Die Version des Bootloaders wird dabei die
  mitgelieferte vom 02.12.2026. Ist der Pi schon neuer, lehnt der Server ab, ebenso bei signiertem Start oder abgeschalteten Updates.
- Währenddessen nicht ausschalten. Startet der Pi danach nicht mehr, hilft eine SD-Karte mit dem Bootloader aus dem
  Raspberry Pi Imager (*Misc utility images*).

## Rettungssystem

*Rettungssystem starten* tippen und den Pi neu starten. Er lädt ein Alpine-Linux in den Arbeitsspeicher, und die Seite zeigt
Adresse und Einmal-Passwort für SSH. Der Befehl `rettung` zeigt Laufwerke und Möglichkeiten:

| Befehl | |
|---|---|
| `rettung pruefen /dev/X`, `rettung reparieren /dev/X` | ext2/3/4, FAT, exFAT, XFS, F2FS, NTFS (nur einfache Fehler), Btrfs (nur prüfen) |
| `rettung lesen /dev/X`, `rettung schreiben /dev/X` | unter `/mnt` einhängen, auch NTFS |
| `rettung system` | in ein installiertes Linux wechseln, etwa um ein Passwort neu zu setzen |
| `rettung aus` | alles aushängen |

Dazu kommen `ddrescue`, `testdisk`, `sgdisk`, `parted`, `smartctl`, `nvme`, `rsync`, `scp` und mehr, `apk add` lädt weitere Programme.

- Von selbst wird nichts eingehängt oder geändert. Beenden im Browser oder mit `reboot` hängt alles sauber aus.
- Es läuft weiter, wenn der Flash-Server neu startet oder nicht erreichbar ist.
- Bei jedem Start gibt es ein neues Passwort und einen neuen SSH-Schlüssel. Am Bildschirm des Pi geht es ohne Passwort.
- macOS (APFS) und BitLocker gehen nicht, WLAN auch nicht.

Ohne Auftrag bietet der Server nichts an, und der Pi startet normal von seinen eigenen Laufwerken.

## Server

Docker auf x86-64 im selben LAN wie der Pi, auch in einem LXC. Belegt werden Port 8090 (Weboberfläche) und UDP 69 (TFTP).

```bash
git clone https://github.com/kernelguru/kernelguru-pi-flash-server /opt/pi-flash-server
cd /opt/pi-flash-server
bash setup.sh
```

Images (`.img`, `.img.gz`, `.img.xz`) im Browser hochladen oder nach `data/images` legen. Das Image von
[malum-linux-builder](https://github.com/kernelguru/malum-linux-builder) erscheint von selbst. Aktualisieren:
`git pull && bash setup.sh`.

Ist Port 8090 schon belegt: `WEB_PORT=8095 bash setup.sh`. Das Script merkt sich den Port in `.env`.

## Pi, einmalig

Unter Raspberry Pi OS, `SERVER` ist die IP des Servers, `PORT` normalerweise 8090:

```bash
curl -s http://SERVER:PORT/pi-setup.sh -o pi-setup.sh && sudo bash pi-setup.sh
sudo reboot
```

Das stellt im Bootloader die Reihenfolge Netzwerk, SD-Karte, NVMe, USB ein (`BOOT_ORDER=0xf4612`) und die Adresse des
Servers (`TFTP_IP`). Dazu kommt die aktuelle LAN-IP des Pi als feste Adresse für den Bootloader (`CLIENT_IP`), weil DHCP
dort nicht immer rechtzeitig klappt. Reserviere sie am besten im Router. Zurück geht es mit `sudo bash pi-setup.sh zurueck`. Der Server braucht eine feste IP. Ohne LAN-Kabel oder bei ausgeschaltetem Server dauert jeder Start etwas länger.

## Der Pi startet trotzdem von der SD-Karte

- Zuerst im Browser auf *Flashen* tippen, dann den Pi neu starten. Ohne offenen Auftrag startet er immer normal.
- `docker logs -f pi-flash-server` zeigt jede Anfrage des Pi. Kommt beim Start keine an, fragt er das Netzwerk nicht:
  `rpi-eeprom-config` auf dem Pi muss `BOOT_ORDER=0xf4612` und die richtige `TFTP_IP` zeigen.
- Nur für den nächsten Start zuerst das Netzwerk: `sudo vcmailbox 0x0003808b 4 4 0xf4612; sudo reboot`

## Sicherheit

- Geschrieben wird erst, wenn du das Laufwerk im Browser bestätigt hast.
- Das Image bekommt nur, wer den Schlüssel des Auftrags hat. Den erhält der erste Pi, der sich nach dem Tippen auf
  *Flashen* meldet. TFTP und HTTP sind unverschlüsselt, also nur im eigenen Netz betreiben.

## Entwicklung

`go test ./...` prüft Server und Schreibprogramm, `test/e2e.sh` den ganzen Ablauf in einem emulierten ARM-Rechner.
Kernel und Gerätebäume kommen unverändert aus [raspberrypi/firmware](https://github.com/raspberrypi/firmware),
der Bootloader aus [rpi-eeprom](https://github.com/raspberrypi/rpi-eeprom) (nur für Raspberry Pi, Lizenz in `/boot/eeprom`),
die Hilfsprogramme aus [BusyBox](https://busybox.net) (GPL-2.0). Lizenz: [GPL-3.0](LICENSE).
