# Picogram

Lightweight [pi.dev](https://pi.dev) agent in Telegram.

Use Pi from a Telegram chat. Send and receive files, follow thinking and progress in a live activity stream, and even keep chatting mid-task.

Optimized for slow servers with little RAM. **~10 MB idle**, **~128 MB active**.

https://github.com/user-attachments/assets/d3dce8b6-04e9-4332-8eb5-0d7c787f2126

## Install or update

```sh
curl -fsSL https://farzher.github.io/picogram/install.sh | sh
```

Updating is graceful. Run `picogram` for interactive settings or `picogram -h` to list commands.

Create your bot and get your token from [@BotFather](https://t.me/BotFather). 

Expand a reply’s activity header and tap **Resume session** to switch back to that conversation at its latest state. This does not rerun the prompt or rewind the session.

### Codemode and web search

Run `picogram` on the server, choose **4) Enable Codemode and web search in Pi**, and confirm. This enables Pi’s built-in Codemode and installs the third-party `npm:pi-web-access` extension for all Pi sessions under the service user. Picogram waits for active replies and restarts. Reload other open Pi sessions with `/reload`.

### Image generation

Ask Picogram to draw an image. It uses Pi’s existing ChatGPT login and saves the PNG for Telegram delivery. No separate API key is needed. This uses the Codex images endpoint, so availability and limits depend on your ChatGPT account.

### Codex usage

With Pi signed in to ChatGPT, `/usage` shows the remaining 5-hour and weekly allowances and when they reset. These limits are shared by everyone using the same Codex account. Picogram reads Pi’s login and checks ChatGPT on demand, caching results for up to a minute.

🟡 marks 30% context used or 20% Codex allowance left. 🔴 marks 40% context used or 10% allowance left. Context warnings are reminders to start fresh, not hard limits.

### Optional ChatGPT backups

Keep your normal Pi login (`/login openai-codex`) as primary. To add a backup, run this on the server as the user who installed Picogram:

```sh
picogram login 1 farzher
```

Pi opens with `/login chatgpt-1-farzher` filled in. Check the name, press Enter and sign into the backup subscription. Exit Pi and repeat with e.g. `picogram login 2 work`. Use a unique positive priority (lowest first) and a short name with letters, digits, hyphens or underscores.

For OpenAI Codex models, Picogram checks the primary first and only tries backups when ChatGPT reports a usage limit. It checks on demand (cached for up to 15 seconds) and returns to the primary when available. An unknown quota doesn't trigger a switch. A request that hits a limit isn't replayed automatically.

Use `/usage` in Telegram to see account names in priority order. Run `picogram login` without arguments and use Pi’s `/logout` to remove a backup. All Telegram users of this installation share these logins.

Swap two current priorities without signing in again. **0 means Picogram’s primary.**

```sh
picogram swap 1 2   # Exchange backups 1 and 2
picogram swap 0 1   # Promote the current first backup; move the primary to slot 1
```

The command prints the new order. Run the same swap again to undo it. Changes apply to the next job, not a running task. Picogram saves only the order in `~/.pi/agent/picogram-order.json`. Pi’s default login, credentials and original provider names stay unchanged. Use the current priorities shown by `/usage` for swaps and the original provider names for `/logout`.

### Personality and memory

- `/var/lib/picogram/SOUL.md`
- `/var/lib/picogram/brain/MEMORY.md`

### Requirements

Linux 5.14+, Pi
