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

On the server, run `picogram login` as the user who installed Picogram. This opens Pi with two extra login slots. Run these commands in Pi, signing in to a different subscription each time. Skip the primary if you're already signed in and omit any backup you don't need.

```text
/login openai-codex
/login chatgpt-backup-1
/login chatgpt-backup-2
```

For OpenAI Codex models, Picogram uses the primary until ChatGPT reports a usage limit, then tries backup 1 before backup 2. It checks again on demand (cached for up to 15 seconds) and returns to the primary when available. An unknown quota doesn't trigger a switch. A request that hits a limit isn't replayed automatically.

Use `/usage` in Telegram to see the signed-in accounts in priority order. To remove a backup, run `picogram login` and use Pi’s `/logout`. These logins are shared by all Telegram users of this installation.

### Personality and memory

- `/var/lib/picogram/SOUL.md`
- `/var/lib/picogram/brain/MEMORY.md`

### Requirements

Linux 5.14+, Pi
