# Picogram

Lightweight [pi.dev](https://pi.dev) agent in Telegram.

Use Pi from a Telegram chat. Send and receive files, follow thinking and progress in a live activity stream, and even keep chatting mid-task.

Optimized for slow servers with little RAM. **~10 MB idle**, **~128 MB active**.

https://github.com/user-attachments/assets/d3dce8b6-04e9-4332-8eb5-0d7c787f2126

## Install or update

```sh
curl -fsSL https://farzher.github.io/picogram/install.sh | sh
```

Updating is graceful. Run `picogram` for settings.

Create your bot and get your token from [@BotFather](https://t.me/BotFather). 

Expand a reply’s activity header and tap **Resume session** to switch back to that conversation at its latest state. This does not rerun the prompt or rewind the session.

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

### Personality and memory

- `/var/lib/picogram/SOUL.md`
- `/var/lib/picogram/brain/MEMORY.md`

### Requirements

Linux 5.14+, Pi
