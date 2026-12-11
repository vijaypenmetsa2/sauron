# Sauron & the Nazgûl

Self-hosted hardware monitoring for all your machines.

- **Sauron** is the main node: a Docker container with a web dashboard. It polls every agent and keeps about an hour of history.
- **Nazgûl** is the agent: one static binary (~10 MB on disk, ~30 MB of RAM) for Linux, Windows, macOS and FreeBSD. It installs as a service that starts at boot, or runs as a Docker container on a Synology or other NAS.

```
  ┌──────────── Sauron (Docker, :8666) ────────────┐
  │  dashboard · history · min/max · installers     │
  └───────┬─────────────┬─────────────┬────────────┘
          │ HTTP :9877  │ (Tailscale) │
     ┌────▼───┐    ┌────▼───┐    ┌────▼───┐
     │ Nazgûl │    │ Nazgûl │    │ Nazgûl │
     │ Linux  │    │Windows │    │ macOS  │
     └────────┘    └────────┘    └────────┘
```

## 1. Run Sauron

On any Docker host (ideally one that's on your tailnet):

```sh
git clone <this repo> sauron && cd sauron
docker compose up -d --build
```

Open `http://<tailscale-ip>:8666`. The first build compiles the agent for every platform and takes a few minutes.

Settings live in `docker-compose.yml` as environment variables:

| Variable | Default | Meaning |
|---|---|---|
| `USERNAME` / `PASSWORD` | *(none)* | Optional: create the dashboard login on first start. The easier way is ⚙ Settings → Login. |
| `TOKEN` | generated, saved in `./data/token` | Shared secret that agents require |
| `PUBLIC_URL` | URL you browse with | Address the install commands tell agents to use |
| `POLL_INTERVAL` | `2s` | Starting refresh rate. Change it live with the ⟳ picker in the top bar (0.5 s to 5 s). The choice is saved, and agents switch their sampling rate to match. |
| `HISTORY_MINUTES` | `60` | Minutes of history kept per node |

## 2. Install a Nazgûl: one line

Click **＋ Nazgûl** in the dashboard. It shows the exact commands with your token filled in.

**Linux / macOS**
```sh
curl -fsSL http://SAURON:8666/install.sh | sudo sh -s -- --token YOUR_TOKEN
```

**Windows** (Administrator PowerShell)
```powershell
& ([scriptblock]::Create((irm http://SAURON:8666/install.ps1))) -Token YOUR_TOKEN
```

**Synology / NAS / any Docker host** (over SSH; uses the stock `alpine` image, nothing to build):
```sh
sudo docker run -d --name nazgul --restart unless-stopped --privileged --network host --pid host   -v /:/host:ro -v /var/run/docker.sock:/var/run/docker.sock -e NAZGUL_HOST_ROOT=/host -e HOST_ETC=/host/etc -e NAZGUL_TOKEN=YOUR_TOKEN   alpine:3.20 sh -c "wget -qO- http://SAURON:8666/docker-entry.sh | sh"
```
The dashboard also shows a docker-compose version you can paste into **Container Manager → Project → Create**.
The container installs `smartctl` and reports every drive's SMART health: temperature, power-on hours, power cycles, reallocated/pending/uncorrectable sectors, SSD wear, data written and unsafe shutdowns. It also reports the NAS model and DSM version, `/volumeN` usage, and the NAS's Docker containers. Drives that have spun down are not woken; they show 💤 standby with their last known data. The agent is downloaded again each time the container starts, so restarting the container updates it.
Why the flags: `--privileged` gives access to the disks for SMART and to `/sys` sensors; `--pid host`, `--network host` and `-v /:/host:ro` let it see the host's CPU, network and volumes instead of the container's own.

The installer:
1. downloads the correct binary for the OS and CPU from Sauron
2. registers it as a boot service (systemd / OpenRC on Linux, a launchd daemon on macOS, a Windows Service on Windows)
3. opens port 9877 in the firewall (Windows Firewall, ufw or firewalld)
4. registers the machine with Sauron, using its Tailscale IP if one exists, so it shows up as a new tab

Optional flags: `--port 9877`, `--name my-host`, `--no-register` (PowerShell: `-Port`, `-Name`, `-NoRegister`).
You can also add a machine by hand with **＋ Nazgûl → Add by address**.

## 3. Update: one line

When a Nazgûl is older than Sauron, it shows **⬆ update available** in the dashboard. Update it in place (its token and port are kept):

```sh
curl -fsSL http://SAURON:8666/update.sh | sudo sh      # Linux / macOS
```
```powershell
irm http://SAURON:8666/update.ps1 | iex                # Windows (Administrator)
```
```sh
sudo docker restart nazgul                             # Docker / Synology (re-downloads on start)
```
To update Sauron itself, redeploy the stack (in Dockhand: sync or redeploy the Git stack).

## 4. Uninstall: one line

```sh
curl -fsSL http://SAURON:8666/uninstall.sh | sudo sh
```
```powershell
irm http://SAURON:8666/uninstall.ps1 | iex
```
```sh
sudo docker rm -f nazgul     # Docker / Synology
```
After that, remove the node in the dashboard (**Edit / Remove** on its page).

## What gets collected

| | Linux | Windows | macOS |
|---|---|---|---|
| CPU usage (total + per core), load | ✅ | ✅ | ✅ |
| CPU clocks per core | ✅ cpufreq | ✅ with LHM¹, otherwise effective clock | ✅ powermetrics |
| CPU temp | ✅ hwmon (coretemp/k10temp/zenpower/Pi) | ✅ with LHM¹, otherwise ACPI zones | Intel ✅ / Apple Silicon ✗² |
| CPU package power | ✅ RAPL | ✅ with LHM¹ | ✅ powermetrics |
| All hwmon sensors (fans, voltages, currents, powers) | ✅ | ✅ with LHM¹ | partial |
| NVIDIA GPU (load, VRAM, temp, power, clocks, fan) | ✅ nvidia-smi | ✅ nvidia-smi | — |
| AMD GPU | ✅ amdgpu sysfs | ✅ with LHM¹ | — |
| Apple / Intel iGPU | — | ✅ with LHM¹ | ✅ load, power, clock |
| RAM, swap, volumes, disk I/O, network per interface | ✅ | ✅ | ✅ |
| Disk temps | ✅ NVMe/drivetemp, plus `smartctl` if installed | ✅ with LHM¹ or `smartctl` | `smartctl` if installed |
| Drive health (SMART: power-on hours, cycles, bad sectors, wear, TB written) | ✅ needs `smartctl` (bundled in the Docker mode) | ✅ needs `smartctl` | ✅ needs `smartctl` |
| Docker containers (CPU, mem, net, block I/O) | ✅ | ✅ Docker Desktop | ✅ |
| Proxmox VMs + LXCs (CPU, mem, disk, net, disk I/O) | ✅ auto-detected via `pvesh` | — | — |

¹ **Windows:** Windows has no built-in API for most hardware sensors. For the full HWMonitor-style readout, run [LibreHardwareMonitor](https://github.com/LibreHardwareMonitor/LibreHardwareMonitor) and turn on **Options → Remote Web Server** (port 8085). Nazgûl finds it automatically, or reads its WMI provider. You can set it to start minimized with Windows.

² Apple Silicon has no public temperature API. Power, clocks and GPU load are still shown.

The Min/Max columns in the sensor tables are tracked by Sauron from the time it starts.

## Email alerts

Sauron checks every reading against fixed limits and emails you when something goes wrong, then again when it's back to normal. No AI or cloud service is involved. Set it up in ⚙ Settings → **Notifications**.

| Alert | Default |
|---|---|
| CPU temperature (not checked on VMs) | ≥ 85 °C |
| GPU temperature | ≥ 85 °C |
| SSD / NVMe temperature | ≥ 50 °C |
| HDD temperature | ≥ 40 °C |
| Drive self-assessment FAILED | on |
| Bad sectors (reallocated, pending, uncorrectable): alerts when they appear and again when the count grows | on |
| NVMe media errors | on |
| SSD life used | ≥ 90 % |
| Machine not reporting | 10 minutes |

- Set any limit to 0 to turn that check off.
- A temperature must stay over its limit for 2 readings in a row, and clears 3 °C below it, so brief blips don't flood your inbox.
- Alerts found close together go out as one email. It has one section per scenario and lists only the ones that triggered. You get no repeats while a problem continues.
- Active alerts also show as a banner on the overview, a badge on the machine's card, and a note on its page, even if email is off.
- Email goes through any SMTP account. For Gmail, use `smtp.gmail.com`, port 587 (STARTTLS) and an app password (not your normal password). The SMTP password is stored only in `data/alerts.json` (mode 0600) and is never shown again in the dashboard.

## Rearranging the overview

Click the ✎ button next to ⚙ Settings to enter edit mode, then drag tiles to rearrange them within their section (summary tiles, plug tiles, machine cards). Click ✓ to save, or press Esc to cancel. The layout is stored on the Sauron server, so every browser shows the same one. Machine order also sets the tab order.

## VMs: link a Nazgûl to its host

If you run a Nazgûl inside a VM or LXC, open that machine's page → **Edit** and set **Runs on** to its host. You can also pick which Proxmox VM it is; Sauron pre-fills this when the VM's name matches a guest on a Proxmox host.

- The VM keeps its own tab and card, tagged "VM 104 on proxmox-host". Place it anywhere with the ✎ layout editor.
- Overview totals (memory, average CPU, threads, network, power) count physical machines only, so a VM's resources aren't counted twice.
- On the host's page, that guest's row in the Proxmox table links to the VM's Nazgûl.
- CPU temperature is hidden for VMs, which have no real one. Agents also detect when they run inside a VM, so this works even for VMs you haven't linked.

## Wall power: Tapo smart plugs

Sauron can read TP-Link Tapo energy-monitoring plugs (P110, P115, P110M) directly on your network. No cloud, and no agent needed on the plug.

1. Open ⚙ Settings → **Power plugs** and enter the email and password of the Tapo app account the plugs are set up with.
2. Add each plug by its LAN IP address and pick the machine it powers.

The overview then shows a total wall-power tile, and a tile for each plug with live watts, today's and this month's kWh, and a power graph. Plug tiles share a row: 1 fills it, 2 split it, up to 4 per row. Each linked machine's card also gets a "Wall power" row. The machine's page gets a Wall power tile and a Wall line in its Power Draw chart.

- Give each plug a fixed IP in your router.
- If a plug reports "login rejected", turn on **Third-Party Compatibility** in the Tapo app (Me → Third-Party Services).
- The Sauron container must be able to reach the plugs on your LAN.
- The Tapo password is never stored. Sauron keeps only the hash the plug's local protocol (KLAP v2) needs, in `data/tapo.json` (mode 0600).

## Resource use

- The agent caps itself with a 40 MB Go soft memory limit and aggressive GC. Measured on a typical 8-core desktop at the fastest 0.5 s rate: about 28 MB of RAM and 1.25% of one core, which is under 0.1% of the whole CPU.
- The fast loop (CPU, RAM, disk, network, sysfs sensors) runs at Sauron's refresh rate, from 0.5 s to 5 s. Slower collectors run less often: nvidia-smi every 2 s or more, Docker every 5 s or more, Proxmox every 10 s, SMART every 60 s. On Windows, WMI is sampled at most every 3 s.
- If Sauron hasn't polled for 60 s, the agent switches to idle mode and collects only every 15 s.
- Disks in standby are never woken up for SMART reads.

## Security

- Agents reject any request that doesn't carry the token (`Authorization: Bearer …`).
- The agent keeps the token in a file only root/Administrators can read (`/etc/nazgul/token`, or `C:\ProgramData\Nazgul\token` on Windows), never on its command line, where any local user could see it with `ps`. Docker mode passes it as the `NAZGUL_TOKEN` environment variable. Agents installed before v1.3.0 still have it on the command line: re-run the install command once on each machine to move it.
- Sauron only answers to host names you'd really use (IP addresses, `localhost`, Tailscale MagicDNS names, `.local`/`.lan`-style names, and the `PUBLIC_URL` host). This blocks DNS-rebinding attacks from malicious websites. If you reach Sauron through your own domain, list it in `ALLOWED_HOSTS`.
- The dashboard runs under a strict Content-Security-Policy (no inline scripts), and everything agents report is escaped before display, so a compromised machine can't inject code into your browser.
- Agent traffic is plain HTTP. Keep it on Tailscale or your LAN, and don't expose port 9877 to the internet.
- **Dashboard login:** open ⚙ Settings → Login and set a username and password. After that, everything except the installer downloads needs a sign-in.
  - The password is stored only as a salted PBKDF2-HMAC-SHA256 hash (600,000 rounds) in `data/auth.json` (mode 0600).
  - Sessions are random 256-bit tokens in an HttpOnly, SameSite=Strict cookie, valid for 30 days. Changing the password signs out every other browser.
  - After 5 wrong passwords, that IP is locked out for 1 minute, doubling on each further miss up to about an hour. Cross-origin requests that try to change anything are rejected.
  - **Forgot the password?** Delete `data/auth.json` and restart Sauron.
- Turn the login on if anyone else can reach the dashboard, because the dashboard shows the agent token.

## Agent CLI

```
nazgul run       [--port 9877] [--interval 2s] [--bind 0.0.0.0]   # token: file, NAZGUL_TOKEN or --token
nazgul install   [same flags]        # register the boot service
nazgul uninstall | start | stop | restart | status | version
```
Raw data: `curl -H "Authorization: Bearer TOKEN" http://host:9877/api/v1/stats`

## Project layout

```
cmd/nazgul/        agent (collectors per OS: sensors_linux/windows/darwin.go, docker, proxmox, nvidia, smart)
cmd/sauron/        server, with web/ (dashboard) and scripts/ (installers) embedded in the binary
internal/model/    JSON types shared by both
Dockerfile         builds Sauron + Nazgûl for 9 OS/arch targets
```

## License

[GPL-3.0](LICENSE)
