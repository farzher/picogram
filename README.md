# Picogram

Lightweight [pi.dev](https://pi.dev) agent in Telegram.

Use your existing Pi setup from a private Telegram chat. Send files, follow Pi’s progress in a clear, live activity stream, and resume sessions in your terminal.

Designed for slow Linux servers with little RAM, Picogram starts Pi only when needed and runs one task at a time. RAM usage: **~10 MB idle**, **~128 MB active**.

https://github.com/user-attachments/assets/6717982c-c09b-4720-956e-6a719b799200

## Install or update

Run as your usual Pi user, without `sudo`:

```sh
wget -O ~/picogram.sh https://github.com/farzher/picogram/releases/latest/download/picogram.sh && bash ~/picogram.sh
```

On first install, enter your numeric Telegram user ID and a dedicated bot token from [@BotFather](https://t.me/BotFather). Send `/help` to your bot.

Run `picogram` on the server to change settings.

**Access:** Authorized Telegram users can run commands as your Linux user. Root access is off by default.

## Dependencies

- Linux 5.14+ (x86-64 or ARM64) with systemd
- Pi 1.10+ with Node.js
- Bash, `wget`, `sudo`, `tar`, `gzip`, and `flock` (for updates)
