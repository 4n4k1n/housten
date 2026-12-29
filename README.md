# Housten

Call your server, give it a task, and it calls you back when the task is done.

```
Phone ⇄ Twilio ⇄ Vapi (Deepgram STT → OpenRouter LLM → TTS)
                  │ webhook: assistant-request / tool-calls / end-of-call-report
                  ▼
        Pangolin (VPS) → tunnel → ThinkPad → VM: housten :8080
                  │ queue, one task at a time
                  ▼
        claude -p (Claude Max) → Gitea, Dokploy, Pangolin APIs
                  │ structured result {summary, email}
                  ▼
        Vapi outbound call: reads the summary, "send?" → send_email → Resend
```

- Only `HOUSTEN_OWNER_PHONE` gets an assistant. Every other caller is rejected during `assistant-request`.
- The agent never holds mail, Vapi or Resend credentials, because `HOUSTEN_*` vars are stripped from its environment. Emails only go out after you say "send" on the callback.
- Quiet hours (22–08 by default) hold callbacks until morning. If a callback isn't answered, Housten retries once after 5 minutes, then emails you the result.

## Build

```sh
go test ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o housten .
```

## Setup

### 1. VM (Debian host)

```sh
sudo apt install qemu-kvm libvirt-daemon-system virtinst iptables-persistent

# libvirt NAT network (not active by default on some installs)
sudo virsh net-info default >/dev/null 2>&1 || sudo virsh net-define /usr/share/libvirt/networks/default.xml
sudo virsh net-start default 2>/dev/null; sudo virsh net-autostart default

# Docker (Dokploy) sets FORWARD policy DROP -> VM has no internet. Allow the libvirt bridge:
sudo iptables -I DOCKER-USER -i virbr0 -j ACCEPT
sudo iptables -I DOCKER-USER -o virbr0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
sudo netfilter-persistent save

sudo virt-install --name housten --vcpus 2 --memory 6144 --disk size=40 \
  --os-variant debian13 --location https://deb.debian.org/debian/dists/trixie/main/installer-amd64/ \
  --network network=default --graphics none --extra-args console=ttyS0
sudo virsh autostart housten
```

Inside the VM (find IP: `sudo virsh net-dhcp-leases default`, then ssh in; console shows nothing until grub fix):

```sh
sudo sed -i 's/^GRUB_CMDLINE_LINUX=""/GRUB_CMDLINE_LINUX="console=ttyS0"/' /etc/default/grub && sudo update-grub

# Go (Debian's package is too old, need >= 1.26)
sudo apt install -y git curl
curl -fsSL https://go.dev/dl/go1.26.4.linux-amd64.tar.gz | sudo tar -C /usr/local -xz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc && source ~/.bashrc

# build (private repo: GitHub token as password)
git clone https://github.com/<you>/housten.git ~/housten
cd ~/housten && go build -o housten . && sudo cp housten /usr/local/bin/

# agent user, no sudo
sudo adduser --disabled-password --gecos "" housten
sudo cp agent/CLAUDE.md /home/housten/CLAUDE.md && sudo chown housten:housten /home/housten/CLAUDE.md
sudo -iu housten bash -c 'curl -fsSL https://claude.ai/install.sh | bash && ~/.local/bin/claude setup-token'
# -> save token as CLAUDE_CODE_OAUTH_TOKEN

# service (fill the env file before starting, housten exits on missing values)
sudo mkdir -p /etc/housten && sudo cp deploy/housten.env.example /etc/housten/housten.env
sudo chmod 600 /etc/housten/housten.env
sudo cp deploy/housten.service /etc/systemd/system/ && sudo systemctl daemon-reload
sudo systemctl enable --now housten
journalctl -u housten -f
```

Update later: `cd ~/housten && git pull && go build -o housten . && sudo cp housten /usr/local/bin/ && sudo systemctl restart housten`

The VM reaches Gitea and Dokploy through the host's LAN IP. It gets no SSH keys to the host and no Docker socket.

### 2. Pangolin

1. Enable the Integration API (it is off by default) by adding the following to the Pangolin `config.yml`:
   ```yaml
   flags:
     enable_integration_api: true
   ```
   It listens on port 3003, so expose it the way the [docs](https://docs.pangolin.net/self-host/advanced/integration-api) describe, then restart Pangolin.
2. Create an org API key with permissions for resources, targets and domains. Put it in `PANGOLIN_TOKEN`, and the org and site IDs in the env file.
3. Create a resource `housten.anakin-pregitzer.de` with target `<VM IP>:8080` and **SSO off**. Vapi's servers can't log in, so Housten checks `X-Vapi-Secret` itself.
4. Make sure the DNS has `*.anakin-pregitzer.de` pointing to the VPS (Namecheap), so new subdomains work without DNS changes.

### 3. Gitea and Dokploy

1. Deploy Gitea in Dokploy, create a user `housten` and a token, then set `GITEA_*`.
2. In Dokploy, add the Gitea provider (set `DOKPLOY_GITEA_ID`), create a project "housten-sites" (`DOKPLOY_PROJECT_ID`), and create an API key (`DOKPLOY_TOKEN`).
3. Set `TRAEFIK_TARGET` to the host IP and port of Dokploy's Traefik, as seen from the Pangolin site (newt).

### 4. Resend

Add the domain `anakin-pregitzer.de` in Resend and copy the DNS records it shows into Namecheap. Wait until Resend reports the domain as verified, then set `HOUSTEN_RESEND_API_KEY`.

### 5. Twilio and Vapi

1. Twilio: buy a German number (address proof takes a few days; use a test number until then).
2. Vapi dashboard: add your OpenRouter key under provider credentials, and import the Twilio number (account SID + auth token).
3. Generate the secret with `openssl rand -hex 32`. Put it in `HOUSTEN_VAPI_SECRET` and in `vapi/assistant.json` (do not commit the filled-in file).
4. Create the assistant, then pick a multilingual voice for it in the dashboard (e.g. ElevenLabs `eleven_multilingual_v2`):
   ```sh
   curl -X POST https://api.vapi.ai/assistant -H "Authorization: Bearer $VAPI_KEY" \
     -H "Content-Type: application/json" -d @vapi/assistant.json
   ```
   Put the returned `id` in `HOUSTEN_VAPI_ASSISTANT_ID`.
5. Point the phone number at Housten with **no assistant attached**, so every inbound call goes through `assistant-request`:
   ```sh
   curl -X PATCH https://api.vapi.ai/phone-number/$PHONE_ID -H "Authorization: Bearer $VAPI_KEY" \
     -H "Content-Type: application/json" \
     -d '{"assistantId":null,"server":{"url":"https://housten.anakin-pregitzer.de/vapi","headers":{"X-Vapi-Secret":"<secret>"}}}'
   ```
   Put `$PHONE_ID` in `HOUSTEN_VAPI_PHONE_NUMBER_ID`.
6. Choose the model: `google/gemini-2.5-flash` is a placeholder. Pick any fast model on OpenRouter; time to first token matters more than how smart it is.

## Test

```sh
curl https://housten.anakin-pregitzer.de/health      # ok
```

Then call the number and say: "Write an email to me@example.com, subject test, saying hello."

## Known limits

- All state is in memory, so a restart loses queued tasks and pending drafts.
- `send_email` applies to the most recent draft only.
- Caller ID can be spoofed. Add a spoken PIN to the system prompt if that worries you.
