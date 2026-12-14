# Setup guide for an AI agent

This file is written for an AI agent (Claude Code or similar) that installs Ground Control for a person. A person can follow it too.

[README.md](README.md) explains what Ground Control is and how to use it.

## Rules for the agent

1. **Ask before you act.** Collect the answers in step 1 first. Then show the plan and wait for "yes".
2. **Never handle secrets.** The person types passwords, API keys, access tokens, private keys and the setup code. Do not ask for them in chat. Do not print, read or copy them.
3. **Do not print the setup code.** It is in the log. Read logs with this filter:

   ```bash
   docker logs ground-control 2>&1 | grep -v 'setup token'
   ```

4. **Get a clear "yes" before** you use `sudo`, install software, edit `/etc/hosts`, change a firewall or DNS, rename the computer, or open a port to a network.
5. **Do not damage what exists.** Never remove a container, volume or folder you did not create in this session.
6. **Tell the truth.** After each step, run its check. If a check fails, say so and stop.

## What Ground Control can do to the computer

Tell the person this before anything else, and get their agreement:

- It uses the Docker socket. This equals administrator (root) access to that computer.
- Its agents run commands without asking, inside their containers.
- A separate server or spare computer is the safest place for it.

## Step 1. Ask the person

Ask these together. Suggest the default.

| # | Question | Choices | Default |
| --- | --- | --- | --- |
| 1 | Where should it run? | This computer, or a remote server | This computer |
| 2 | Remote only: how do I log in? | `user@address`, using an SSH key that already works | |
| 3 | How will you open it? | See [Step 4](#step-4-choose-how-to-open-it): A, B, C or D | A here, B on a server |
| 4 | Which name or domain? | Only for C and D | `gc.local` for C |
| 5 | Which projects? | Git repository addresses on GitHub or Gitea | |
| 6 | How will it use Claude? | Claude account sign-in, `claude setup-token`, or an API key | Account sign-in |
| 7 | Which name and email go on commits? | | |
| 8 | Do you want Right Hand's working rules? | Yes or no | Yes |
| 9 | Do you want Telegram? | Yes or no | No |

Do not ask for any secret value here.

## Step 2. Check the computer

For a remote server, run every command through SSH, such as `ssh user@server 'docker version'`.

```bash
uname -sm
```

```bash
docker version
```

```bash
docker compose version
```

```bash
git --version
```

```bash
df -h .
```

Needed: Linux or macOS, amd64 or arm64, Docker with the Compose plugin, git, and 10 GB free.

If Docker is missing, ask to install it, and use the official instructions:

- Linux: <https://docs.docker.com/engine/install/>
- macOS: Docker Desktop or OrbStack

On Linux, the user must be able to run `docker` without `sudo`. Adding them to the `docker` group needs `sudo` and a new login.

**Look for an existing installation:**

```bash
docker ps -a --format '{{.Names}}' | grep -E '^(ground-control|rustfs|traefik|docs|gc-.*)$'
```

No output means the names are free. **If anything is listed, stop.** Ask the person. It is either an installation you must not overwrite, or another program using the same name.

```bash
docker ps --format '{{.Names}} {{.Ports}}' | grep -E ':(8765|80|443)->'
```

Port 8765 must be free. Choice D also needs 80 and 443.

## Step 3. Install

```bash
git clone https://github.com/ay-b/ground-control.git
```

```bash
cd ground-control
```

Create `.env`. If the file already exists, stop and ask.

```bash
printf 'GC_DATA_DIR=%s\nGC_UID=%s\n' "$HOME/.local/state/ground-control" "$(id -u)" > .env
```

```bash
mkdir -p -m 700 "$HOME/.local/state/ground-control"
```

Linux only. Find the group of the Docker socket:

```bash
stat -c %g /var/run/docker.sock
```

If it is not `0`, add it:

```bash
echo "DOCKER_GID=$(stat -c %g /var/run/docker.sock)" >> .env
```

Build. This takes several minutes. Run it so that it cannot be cut off by a time limit.

```bash
docker compose --profile build build
```

Start:

```bash
docker compose up -d
```

Check. The second command prints `ok` when the program answers.

```bash
docker compose ps -a
```

```bash
docker exec ground-control /gc health && echo ok
```

`rustfs-init` must show `Exited (0)`. `ground-control`, `rustfs` and `docs` must be running.

## Step 4. Choose how to open it

Ground Control answers only to names listed in `GC_HOSTS`. Any other name gets "unknown host name" (error 421). Write a name the way the browser sends it: add `:port` unless the port is 80 or 443.

Keep `127.0.0.1:8765` and `localhost:8765` in the list in every case.

| Choice | Address | Who can reach it | Needs |
| --- | --- | --- | --- |
| A. This computer only | `http://127.0.0.1:8765` | You, on that computer | Nothing |
| B. SSH tunnel | `http://127.0.0.1:8765` | You, from any computer with SSH access | SSH |
| C. Local name | `https://gc.local` | Devices on your home or office network | A reverse proxy |
| D. Public domain | `https://gc.example.org` | The whole internet | A domain, a server with a public address |

Recommend A or B unless the person needs more.

### A. This computer only

Nothing to change.

### B. SSH tunnel to a server

The person runs this on their own computer and keeps it open:

```bash
ssh -N -L 8765:127.0.0.1:8765 user@server
```

Then they open <http://127.0.0.1:8765>.

### C. Local name, such as gc.local

**Only on the same computer?** No proxy is needed. Ask to add this line to `/etc/hosts`:

```
127.0.0.1 gc.local
```

Add to `.env`, then run `docker compose up -d`:

```
GC_HOSTS=127.0.0.1:8765,localhost:8765,gc.local:8765
```

The address is `http://gc.local:8765`. On macOS, a `.local` name in `/etc/hosts` can open slowly. A name such as `gc.test` avoids this.

**From other devices on the network** (phone, second computer), three parts are needed.

**C1. Make the name point at the computer.** If you pick another name than `gc.local`, use it in C2 and C3 too. Pick one:

- Name the computer `gc`. Most devices then find `gc.local` by themselves. macOS: `sudo scutil --set LocalHostName gc`. Linux: `sudo hostnamectl set-hostname gc`, with the `avahi-daemon` package installed. This renames the computer, so ask first.
- Or add a DNS record in the router. Use a name such as `gc.home.arpa`, not `.local`.
- Or add `<computer's network IP> gc.local` to `/etc/hosts` on each device. Phones cannot do this.

**C2. Put HTTPS in front.** Do not send the password over plain HTTP on a network. Install [Caddy](https://caddyserver.com/docs/install) on the computer, not in Docker. Its `Caddyfile`:

```
gc.local {
	tls internal
	reverse_proxy 127.0.0.1:8765
}
```

Ports 80 and 443 must be free.

**C3. Add the name** to `.env`, without a port, then run `docker compose up -d`:

```
GC_HOSTS=127.0.0.1:8765,localhost:8765,gc.local
```

Each device shows a certificate warning until it trusts Caddy's local root certificate. On the computer itself, `caddy trust` installs it. For other devices, see [Caddy's local HTTPS documentation](https://caddyserver.com/docs/automatic-https#local-https).

### D. Public domain

Warn the person first: anyone on the internet will see the login page. One username and password protect full control of the server. There is no second factor. Use a long, unique password.

**Create the account before this step** (Step 5), through choice A or B.

Requirements:

- a server with a public IP address,
- ports 80 and 443 free and open in the provider's firewall,
- a DNS `A` record for the domain that points at the server. Ask the person to create it.

Check the record. It must print the server's address:

```bash
dig +short gc.example.org
```

Add to `.env`. Replace the domain:

```
GC_HOSTS=127.0.0.1:8765,localhost:8765,gc.example.org
GC_WEB=public
GC_REACH=public
GC_TRAEFIK_TLS=0.0.0.0
```

The public domain must be the only name in `GC_HOSTS` that has a dot and no port.

Start with the Traefik proxy. It gets a free Let's Encrypt certificate by itself.

```bash
docker compose --profile artifacts up -d
```

Check after one minute. Both must succeed:

```bash
curl -sS -o /dev/null -w '%{http_code}\n' https://gc.example.org/login
```

```bash
docker logs traefik
```

Note that ports published by Docker bypass the `ufw` firewall.

With choice D, always use `--profile artifacts` when you start or update.

**To go back to private access:** remove the four lines from `.env`, then run:

```bash
docker rm -f traefik
```

```bash
docker compose up -d
```

## Step 5. The person creates the account

Ask the person to run this **themselves**, not through you, and to use the newest line:

```bash
docker logs ground-control 2>&1 | grep 'setup token'
```

Then they open the address from step 4 and add `/setup`. They choose a username and a password, **each at least 12 characters**.

## Step 6. The person finishes in the browser

Guide them one item at a time. They type every secret.

1. **Claude.** Settings > General > **Sign in with Claude**, or paste a token or API key.
2. **Commit identity.** Same page: name and email.
3. **One deploy key per repository.** You may create the pair on their computer:

   ```bash
   ssh-keygen -t ed25519 -N "" -f ~/gc-PROJECT-key
   ```

   Show them only the public file:

   ```bash
   cat ~/gc-PROJECT-key.pub
   ```

   - On GitHub: repository > Settings > Deploy keys > Add deploy key. Paste it. Tick **Allow write access**.
   - In Ground Control: Settings > Security > **Add deploy key**. They paste the private file themselves. On macOS, `pbcopy < ~/gc-PROJECT-key` copies it without showing it.
   - Then delete both files.

4. **Projects.** Settings > Projects > Add project. Use the SSH address, such as `git@github.com:owner/project.git`, and pick the key.
5. **Pull requests, optional.** Settings > General > Git hosts. A token limited to those repositories.
6. **Telegram, optional.** Create a bot with @BotFather. Settings > Integrations > paste the token. Send `/start` to the bot, then approve the chat.
7. **Backup.** Settings > Backup > Download backup. The passphrase cannot be recovered.

## Step 7. Right Hand's rules

If they said yes, run in the `ground-control` folder on the computer that hosts it:

```bash
sh right-hand/install.sh
```

## Step 8. Check and report

```bash
docker exec ground-control /gc health && echo ok
```

```bash
docker ps --format '{{.Names}}: {{.Status}}' | grep -E '^(ground-control|rustfs|docs|traefik|gc-.*):'
```

Then ask the person to send a message to Right Hand and confirm that it answers. An agent's first start takes a while.

Finish with a short report:

- the address to open, and how to reach it (tunnel command, if any),
- the folder with the data, and that `master.key` in it must stay private,
- how to stop and update it (see [README.md](README.md)),
- what did not work or was not done.

## If something fails

See **Common problems** in [README.md](README.md). Read logs without the setup code:

```bash
docker logs ground-control 2>&1 | grep -v 'setup token' | tail -50
```

```bash
docker compose logs rustfs-init
```

## What has not been tested

The host names, the secure cookie behind an HTTPS proxy and the public route file were checked on a test copy. A full run of this guide was not done. Caddy, a real Let's Encrypt certificate and `right-hand/install.sh` were not tried.
