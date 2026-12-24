# Ground Control

Run several AI coding agents from one web page.

- You give Ground Control your git projects.
- Each project gets its own agent. An agent is Claude Code running in its own container.
- One more agent, **Right Hand**, is your assistant. You talk to it. It talks to the others.
- When an agent needs a decision or a permission, a **card** appears. You click an answer.

It runs on your own computer or server, inside Docker.

![Chat: you talk to Right Hand, and see what each agent is doing](docs/images/chat.webp)

![Agents: each agent's task, plan, CI results and pull requests](docs/images/agents.webp)

*The screenshots show made-up demo projects.*

## Before you start: read this

- **Ground Control gets full control of the computer it runs on.** It uses the Docker socket, which equals administrator (root) access. Use a computer or server that you can afford to hand over. A separate server is best.
- **Agents act on their own.** Inside their container they can run any command. The default permission mode is `auto`.
- **Agents use your Claude account.** Several agents use up your plan limits, or your API budget, faster.
- **Never open the dashboard to the internet without protection.** By default only your own computer can reach it. Keep it that way.

## What you need

| Need | Details |
| --- | --- |
| A computer | Linux, or macOS with Docker Desktop or OrbStack. Intel/AMD (amd64) or ARM (arm64). |
| Docker | Docker Engine with the Compose plugin. |
| git | To download Ground Control. |
| Disk space | Keep at least 10 GB free. |
| Claude | A Claude account you can sign in with, or an Anthropic API key. |
| Your projects | Git repositories on GitHub or Gitea that you are allowed to push to. |

Check Docker first. Both commands must print a version:

```bash
docker version
```

```bash
docker compose version
```

## Install with an AI agent (easiest)

An AI agent such as [Claude Code](https://claude.com/claude-code) can do the setup for you. It asks where to install, how you want to open it (this computer, a server, a name such as `gc.local`, or your own domain), and runs the commands.

1. Install the agent on your own computer.
2. Start it in an empty folder.
3. Paste this:

   ```text
   Install Ground Control for me. Get https://github.com/ay-b/ground-control
   and follow SETUP.md in it exactly. Ask me its questions first. Never ask me
   to paste passwords, keys or tokens into this chat.
   ```

4. Answer the questions. Read each command before you allow it.

Type passwords, keys and tokens only into Ground Control's own pages or your git host.

## Install by hand

Run these on the computer that will host Ground Control. To open it under a local name or your own domain, see [SETUP.md](SETUP.md#step-4-choose-how-to-open-it).

**1. Download it.**

```bash
git clone https://github.com/ay-b/ground-control.git
```

```bash
cd ground-control
```

**2. Choose where your data lives.** This writes two settings into a file named `.env`.

```bash
echo "GC_DATA_DIR=$HOME/.local/state/ground-control" > .env
```

```bash
echo "GC_UID=$(id -u)" >> .env
```

```bash
mkdir -p -m 700 "$HOME/.local/state/ground-control"
```

**3. Linux only: check who owns the Docker socket.**

```bash
ls -ln /var/run/docker.sock
```

The fourth column is a group number. If it is not `0`, add it to `.env`. For example, for group `999`:

```bash
echo "DOCKER_GID=999" >> .env
```

**4. Build.** The first build downloads a lot and takes several minutes.

```bash
docker compose --profile build build
```

**5. Start.**

```bash
docker compose up -d
```

**6. Get your one-time setup code.**

```bash
docker logs ground-control
```

Find the line `FIRST RUN: open /setup and enter this setup token: ...`. The code changes at every start until you create your account. Use the newest one. Keep it private.

## First setup

**1. Create your account.** Open <http://127.0.0.1:8765/setup>. Enter the setup code, a username and a password. Username and password need **at least 12 characters each**.

**Using a remote server?** Run this on your own computer, then open the same address there. Replace `user@server` with your login.

```bash
ssh -L 8765:127.0.0.1:8765 user@server
```

**2. Connect Claude.** Go to **Settings > General**. Use **Sign in with Claude**, or paste one of these:

- a token made by the command `claude setup-token`,
- an Anthropic API key.

On the same page, set the name and email that agents put on their commits.

**3. Add a key for your project.** Go to **Settings > Security** and press **Add deploy key**. The key lets the agent read and push your code. The easiest way:

1. Make a key pair on your computer, without a password:

   ```bash
   ssh-keygen -t ed25519 -N "" -f ~/gc-project-key
   ```

2. On GitHub, open your repository, then **Settings > Deploy keys > Add deploy key**. Paste the content of `gc-project-key.pub`. Tick **Allow write access**.
3. In Ground Control, paste the content of `gc-project-key` (the file without `.pub`).
4. Delete both files from your computer.

GitHub accepts one deploy key for one repository only. Make a new pair for each project.

**4. Add the project.** Go to **Settings > Projects > Add project**. Enter the repository address and pick the key. For an SSH key, use the SSH address, such as `git@github.com:you/project.git`.

A new agent appears on the dashboard. Its first start takes a while.

**5. Optional: let agents open pull requests.** Go to **Settings > General > Git hosts**. Add an access token for GitHub or Gitea and press **Test and save**. Give the token access only to the repositories you added.

**6. Set up Right Hand.** See the next section.

### Sign in with passkeys (optional)

With `GC_PASSKEY_ORIGIN` set, a passkey is the only way in: there is no password and no setup page, and every sign-in needs the device and your fingerprint, face or PIN.

Passkeys need an `https://` address with a certificate the browser trusts, under a host name. An IP address does not work. One way, private to your own devices, is `tailscale serve --bg http://127.0.0.1:8765`.

```sh
# .env
GC_HOSTS=127.0.0.1:8765,localhost:8765,box.example.ts.net
GC_PASSKEY_ORIGIN=https://box.example.ts.net
```

```sh
docker compose up -d
docker exec ground-control /gc enroll   # prints a link: it works once, for 15 minutes
```

Open the link and create the passkey. The browser can also put it on your phone by a QR code.

- **Another device:** open `/enroll` where you are signed in.
- **A lost device:** remove its passkey in Settings > Security. All browsers are signed out.
- **All passkeys lost:** run `gc enroll` again.
- A passkey belongs to the host name. If the name changes, or after a restore from a backup (passkeys are not in it), enroll again.
- Switching this on ends the password sign-in; sessions from it end when the first passkey is registered. Unset the variable to go back.

## Right Hand

Right Hand is created automatically. It has no repository. Use it as your single point of contact:

- "Ask the shop project to fix the login page."
- "What is everyone working on?"
- "Only tell me when something needs my decision."

### Install the Right Hand skill

This folder holds working rules for Right Hand:

- `right-hand/right-hand.md`: how it reports to you, follows up on orders and keeps a decision log.
- `right-hand/skills/archivarius/`: a small skill that offers to keep useful documents.

Install them once, after `docker compose up -d`:

```bash
sh right-hand/install.sh
```

The script copies both into the Right Hand container and restarts it. They stay after updates. To change the rules, edit `right-hand/right-hand.md` and run the script again.

The rules keep Right Hand's messages to 140 characters. Change that line if you want longer answers.

## Daily use

Open <http://127.0.0.1:8765> and sign in.

| You want to | Do this |
| --- | --- |
| Give an order | Write to Right Hand, or to one agent, and press **Send**. |
| Show a file or picture | Drop it on the message box. |
| Answer a question | Open the card and pick an answer. |
| Allow an action | Press **Allow once**, **Allow always (this rule)** or **Deny**. |
| Interrupt an agent | Press **Stop**. |
| See past decisions | Open **D.Log**. |
| See documents agents kept | Open **Docs**. |

Tell agents to **commit and push** their work. Work that is only inside a container is lost if the project is removed.

**Removing a project** (Settings > Projects > Remove project) deletes its container and everything not pushed.

### Telegram (optional)

Chat with Right Hand from your phone.

1. In Telegram, ask **@BotFather** for a new bot. Copy its token.
2. In Ground Control, go to **Settings > Integrations**, paste the token and press **Save token**.
3. Send `/start` to your new bot.
4. Back in Ground Control, approve the chat.

Only the approved chat is accepted. Your messages then pass through Telegram's servers.

## Stopping and starting

Agents run in their own containers. `docker compose stop` alone does **not** stop them.

**Stop everything.** First the main service, then the agents:

```bash
docker compose stop
```

```bash
docker stop $(docker ps -q --filter "name=^gc-")
```

The second command prints an error if no agent is running. That is fine. It stops every container whose name starts with `gc-`.

**Start again.** The main service starts the agents again by itself.

```bash
docker compose up -d
```

Containers are set to restart after a reboot, unless you stopped them yourself.

## Updating

Run in the `ground-control` folder:

```bash
git pull --ff-only
```

```bash
docker compose --profile build build
```

```bash
docker compose up -d
```

If you changed the Right Hand rules, keep a copy before `git pull`.

## Backups

Go to **Settings > Backup**, type a passphrase (at least 12 characters) and press **Download backup**.

- **The passphrase cannot be recovered.** Store it safely.
- The backup holds your projects, keys, tokens and settings. Chat history is optional.
- It does **not** hold your account, the agents' files or stored documents. After a restore, create the account again.

To restore, use **Settings > Backup > Import a backup**. It checks the file first and changes nothing until you confirm.

Your data folder also holds `master.key`. It unlocks the saved secrets. Never share that folder.

## Uninstall

This deletes your data. Make sure your work is pushed and your backup is saved.

1. Stop everything (see above).
2. Remove the containers:

   ```bash
   docker compose down
   ```

   ```bash
   docker rm $(docker ps -aq --filter "name=^gc-")
   ```

3. Remove the agents' storage. List it, check the names, then remove each one with `docker volume rm NAME`:

   ```bash
   docker volume ls --filter "name=gc-"
   ```

4. Delete the data folder `~/.local/state/ground-control`.
5. Delete the deploy keys and tokens on GitHub or Gitea.

## Common problems

**The page says "unknown host name" (error 421).**
You opened Ground Control under a name it does not know. Add the name to `.env`, then run `docker compose up -d`. Keep `127.0.0.1:8765` first:

```
GC_HOSTS=127.0.0.1:8765,localhost:8765,gc.example.org
```

**"That is not the setup token from the log".**
The code changed at the last start. Run `docker logs ground-control` and use the newest one.

**"Permission denied" for `docker.sock` in the log.**
Add `DOCKER_GID` to `.env` (Install, step 3). Then run `docker compose up -d`.

**The port is already in use.**
Another program uses port 8765, or another Ground Control already runs on this computer.

**An agent does not start or does not answer.**
Check that Claude is connected in Settings. Then read the logs:

```bash
docker logs ground-control
```

```bash
docker ps -a --filter "name=^gc-"
```

```bash
docker logs gc-righthand
```

**The `rustfs` container keeps restarting.**
`rustfs` stores files that agents produce. Read its logs:

```bash
docker logs rustfs
```

```bash
docker compose logs rustfs-init
```

Then run `docker compose up -d` again.

**Is it healthy?** This prints nothing and succeeds when all is well:

```bash
docker exec ground-control /gc health
```

## Advanced features

You do not need these to start.

- **Public links to stored files.** Needs a domain name and ports 80 and 443. Set it in **Settings > General**, then run `docker compose --profile artifacts up -d`.
- **Moving to another server.** **Settings > Haul-out** moves Ground Control over SSH. The target needs Debian or Ubuntu. It installs third-party software (`kiri`) there. Unpushed agent work is not moved. Make a backup first.
- **Self-deploy.** Ground Control can rebuild itself after you approve a card. It works only with your own copy on a **Gitea** server: add that copy as a project, set `GC_SOURCE=<its HTTPS address>` in `.env`, then run `docker compose up -d`. This download has no automated tests, so a self-deploy does not test your changes.
- **Shared rules for all agents.** Set `GC_BOILERPLATE=<HTTPS address>` to your own rules repository on **Gitea**. It needs a `sync.sh` script and a `shared/CLAUDE.md` file. None is included here.

## What is in this folder

| Path | Contents |
| --- | --- |
| `compose.yml` | What Docker starts. |
| `Dockerfile*` | How each image is built. |
| `cmd/`, `internal/` | The program source code. |
| `deploy/` | Scripts for self-deploy. |
| `docs-site/` | The builder for the Docs pages, with the Hugo Book theme. |
| `right-hand/` | The Right Hand rules, skill and installer. |
| `SETUP.md` | Installation guide for an AI agent. |

## What has not been tested

The commands above were checked against the source code. All five images build on an Apple Silicon Mac. A full install on a fresh computer was not run, and neither was `right-hand/install.sh`. Please report what fails.
