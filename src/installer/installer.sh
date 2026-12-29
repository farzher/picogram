#!/usr/bin/env bash
# The release builder appends a gzip payload. The installed menu is just this header.
set +x
set -euo pipefail
umask 077

fail() { printf 'Picogram: %s\n' "$*" >&2; exit 1; }
manager=/usr/local/libexec/picogram/setup
case "${1:-}" in
  --help|-h)
    printf '%s\n' 'Install or update: bash picogram.sh' 'Queue an unattended update: picogram update' 'After installing, run picogram to view or change settings.'
    exit 0 ;;
  '')
    (( $# == 0 && EUID != 0 )) || fail 'Run as your usual Pi user, without sudo in front.'
    if [[ $0 == "$manager" ]]; then
      exec sudo -- /bin/bash "$0" --manage
    fi
    if [[ -f $manager ]]; then
      printf 'Updating to Picogram @VERSION@…\n'
    else
      printf 'Installing Picogram @VERSION@…\n'
    fi
    pi=$(type -P pi) || fail 'Pi is not on your PATH. Use the same shell where you normally run pi.'
    node=$(type -P node) || fail 'Node.js is not on your PATH. Use the same shell where you normally run pi.'
    exec sudo -- /bin/bash "$0" --install "$pi" "$node" ;;
  --install) (( EUID == 0 && $# == 3 )) || fail 'Run: bash picogram.sh' ;;
  --manage) [[ $0 == "$manager" && $# == 1 && $EUID == 0 ]] || fail 'Run: picogram' ;;
  --update) [[ $0 == "$manager" && $# == 1 && $EUID == 0 ]] || fail 'Run: picogram update' ;;
  --download) [[ $0 == "$manager" && $# == 2 && $EUID == 0 ]] || fail 'Run: picogram update' ;;
  *) fail 'Run with --help for usage.' ;;
esac
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
[[ $(uname -s) == Linux ]] || fail 'Run this on your Linux server.'

if [[ $1 == --install ]]; then
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail 'This installer supports x86-64 and ARM64.' ;;
  esac
  payload=$(awk '/^__PICOGRAM_PAYLOAD__$/ { print NR + 1; exit }' "$0")
  [[ -n $payload ]] || fail 'No payload. Run build.bat or bash build.sh, then use dist/picogram.sh.'
  stage=$(mktemp -d)
  trap 'rm -rf -- "$stage"' EXIT
  tail -n "+$payload" -- "$0" | tar -xzf - -C "$stage" -- "picogram-$arch" picogram.service
fi

[[ -r /sys/fs/cgroup/cgroup.controllers && -d /run/systemd/system ]] || fail 'A systemd host with unified cgroup v2 is required.'
terminal() {
  { exec 3<>/dev/tty; } 2>/dev/null || fail 'Run in a terminal (use ssh -t for a remote command).'
}
account=${SUDO_USER:-}
simple_path='^/[A-Za-z0-9_./+-]+$'
simple_name='^[A-Za-z0-9_.][A-Za-z0-9_.-]*$'
[[ $account =~ $simple_name ]] || fail 'Run from your regular Linux account.'
uid=$(id -u "$account") || fail 'Could not look up your Linux account.'
(( uid != 0 )) || fail 'Run from your regular Linux account.'
service=picogram.service
installed_user=$(systemctl show -p User --value "$service" 2>/dev/null || true)
[[ -z $installed_user || $installed_user == "$account" ]] || fail "Run as $installed_user, the current Picogram user."
config=/etc/picogram

# The agent holds the queue lock until its Telegram reply is delivered. Hand
# installation to systemd outside Pi's cgroup rather than waiting or using &.
if [[ $1 == --update || $1 == --download ]]; then
  [[ $installed_user == "$account" && -s $config/allowed-users && -s $config/telegram-token ]] || fail 'Complete setup in a terminal first.'
  releases=https://github.com/farzher/picogram/releases
  tag_re='^v[0-9]+\.[0-9]+\.[0-9]+$'
  if [[ $1 == --update ]]; then
    url=$(curl -qfsS --max-time 15 -o /dev/null -w '%{redirect_url}' "$releases/latest") || fail 'Could not check GitHub releases.'
    tag=${url#"$releases/tag/"}
    [[ $tag =~ $tag_re ]] || fail 'Unexpected GitHub release tag.'
    current='@VERSION@'
    if [[ $current == v[0-9]* ]] && printf '%s\n' "$tag" "$current" | sort -VC; then
      printf 'No newer Picogram release (installed %s, latest %s).\n' "$current" "$tag"
      exit 0
    fi
    systemd-run --quiet --collect --unit=picogram-update --setenv="SUDO_USER=$account" \
      /bin/bash "$manager" --download "$tag" || fail 'Could not queue update. Check systemctl status picogram-update.'
    printf 'Queued Picogram %s. Restart waits for active replies. Check the running version with /help afterward.\n' "$tag"
    exit 0
  fi
  [[ $2 =~ $tag_re ]] || fail 'Invalid release tag.'
  stage=$(mktemp -d)
  trap 'rm -rf -- "$stage"' EXIT
  curl -qfsSL --proto '=https' --retry 2 --max-time 120 "$releases/download/$2/picogram.sh" -o "$stage/update"
  /bin/bash "$stage/update" --install '@UPDATE_PI@' '@UPDATE_NODE@'
  exit 0
fi

write_config() {
  local tmp
  tmp=$(mktemp "$config/.setup.XXXXXXXX")
  printf '%s\n' "$2" > "$tmp"
  mv -f -- "$tmp" "$config/$1"
}

telegram_settings() {
  local old_ids= ids= old= entered= token= candidate
  local id_re='[1-9][0-9]{0,15}'
  if [[ -r $config/allowed-users ]]; then old_ids=$(<"$config/allowed-users"); fi
  if [[ -r $config/telegram-token ]]; then old=$(<"$config/telegram-token"); fi
  while :; do
    printf 'Telegram user IDs, comma-separated%s: ' "${old_ids:+ [Enter to keep $old_ids]}" >&3
    IFS= read -r entered <&3
    ids=${entered:-$old_ids}
    [[ $ids =~ ^$id_re(,$id_re)*$ ]] && break
    printf 'Use numeric Telegram IDs with no spaces.\n' >&3
  done
  while :; do
    printf 'BotFather token (hidden)%s: ' "${old:+ [Enter to keep]}" >&3
    IFS= read -rs token <&3
    printf '\n' >&3
    candidate=${token:-$old}
    if [[ ! $candidate =~ ^[0-9]+:[A-Za-z0-9_-]+$ || ${#candidate} -gt 256 ]]; then
      printf 'That does not look like a bot token.\n' >&3
    elif [[ -n $old && ${candidate%%:*} != "${old%%:*}" ]]; then
      printf 'Keep the current bot or use a replacement token for the same bot. A different bot needs fresh state.\n' >&3
    else
      break
    fi
  done
  install -d -m 0700 "$config"
  if [[ -n $token ]]; then write_config telegram-token "$token"; fi
  write_config allowed-users "$ids"
}

display_settings() {
  local settings choice details=0
  local labels=(Off On)
  # Before the first menu save, respect existing Environment= overrides.
  if [[ -f $config/display.env ]]; then
    settings=$(<"$config/display.env")
  else
    settings=$(systemctl show -p Environment --value "$service")
  fi
  [[ $settings =~ (^|[[:space:]])PICOGRAM_COMMAND_DETAILS=1($|[[:space:]]) ]] && details=1
  while :; do
    printf '\nDisplay settings · all Telegram clients\n' >&3
    printf '1) Show shell command details: %s (toggle)\n' "${labels[details]}" >&3
    if (( details )); then
      printf 'Warning: Shell commands can expose secrets in Telegram chats.\n' >&3
    fi
    printf 'S) Save and restart Picogram (wait until idle)\nEnter) Back without saving\n> ' >&3
    IFS= read -r choice <&3
    case "$choice" in
      1) details=$((1 - details)) ;;
      s|S)
        write_config display.env "PICOGRAM_COMMAND_DETAILS=$details"
        restart
        printf 'Display settings saved.\n' >&3
        return ;;
      '') return ;;
      *) printf 'Choose 1, S, or Enter.\n' >&3 ;;
    esac
  done
}

restart() {
  systemctl daemon-reload || fail 'Could not reload systemd. Picogram was not restarted.'
  systemctl restart "$service" && systemctl is-active --quiet "$service" || \
    fail 'Picogram restart failed. Run sudo journalctl -u picogram -n 30.'
}

# Keep the normal worker between jobs through the restart.
wait_for_idle() {
  local queue=/var/lib/picogram/state/queue
  [[ -d $queue ]] || return 0
  command -v flock >/dev/null || fail 'Install flock (util-linux) before updating.'
  exec 9<"$queue"
  if ! flock -n 9; then
    printf 'Waiting for the current job and reply to finish. Ctrl+C cancels the update.\n'
    flock 9
  fi
}

enable_pi_tools() (
  printf 'Enable Codemode and install npm:pi-web-access for all Pi sessions as %s?\nThis third-party extension runs as %s. Picogram will restart when idle. [y/N] ' "$account" "$account" >&3
  IFS= read -r answer <&3
  [[ $answer == [yY] ]] || return 0
  wait_for_idle
  node='@UPDATE_NODE@'
  runuser -u "$account" -- env -u PI_CODING_AGENT_DIR PATH="${node%/*}:/usr/local/bin:/usr/bin:/bin" \
    "$node" --input-type=module - '@UPDATE_PI@' 9<&- <<'TOOLS'
import fs from "node:fs";
import { execFileSync } from "node:child_process";

process.chdir(process.env.HOME);
const path = ".pi/agent/settings.json";
const read = () => JSON.parse(fs.readFileSync(path, "utf8").replace(/^\uFEFF/, ""));
const web = settings => settings.packages?.find(p => /^npm:pi-web-access(@|$)/.test(p.source ?? p));
const existing = fs.existsSync(path) && web(read());
const source = existing?.source ?? (existing || "npm:pi-web-access");
execFileSync(process.argv[2], ["install", source], { stdio: "inherit" });

// Re-read after Pi saves the package, using the same lock directory as Pi.
fs.mkdirSync(path + ".lock");
try {
  const settings = read();
  const pkg = web(settings);
  if (!pkg) throw new Error("Pi did not save pi-web-access");
  if (typeof pkg === "object") delete pkg.extensions;
  if (settings.extensions) settings.extensions = settings.extensions.filter(e => e !== "-builtin:codemode");
  const tools = settings.defaultTools;
  const relative = !tools || (tools.length && tools.every(t => /^[+-]/.test(t)));
  settings.defaultTools = (tools ?? []).filter(t => !/^[+-]?codemode$/.test(t));
  settings.defaultTools.push(relative ? "+codemode" : "codemode");
  const target = fs.realpathSync(path);
  const tmp = target + "." + process.pid;
  fs.writeFileSync(tmp, JSON.stringify(settings, null, 2) + "\n", { flag: "wx", mode: 0o600 });
  fs.renameSync(tmp, target);
} finally {
  fs.rmdirSync(path + ".lock");
}
TOOLS
  restart
  printf 'Enabled Codemode and web search. Picogram restarted.\n' >&3
)

if [[ $1 == --manage ]]; then
  terminal
  while :; do
    state=$(systemctl is-active "$service" || true)
    ids=$(<"$config/allowed-users")
    token_status=missing
    [[ ! -s $config/telegram-token ]] || token_status=configured
    printf '\nPicogram @VERSION@ · %s (%s)\nTelegram IDs: %s\nBot token: %s\n\n' "$account" "$state" "$ids" "$token_status" >&3
    printf '1) Edit Telegram settings\n2) Show recent logs\n3) Display settings\n4) Enable Codemode and web search in Pi\nEnter) Exit\n\nRun picogram -h for non-interactive commands.\n> ' >&3
    IFS= read -r choice <&3 || exit 0
    case "$choice" in
      1) telegram_settings; restart ;;
      2) journalctl -u "$service" -n 30 --no-pager >&3 ;;
      3) display_settings ;;
      4) enable_pi_tools ;;
      '') exit 0 ;;
      *) printf 'Choose 1, 2, 3, or 4.\n' >&3 ;;
    esac
  done
fi

systemd_version=$(systemctl show -p Version --value) || fail 'Could not query systemd.'
[[ $systemd_version =~ ^([0-9]+) ]] && (( BASH_REMATCH[1] >= 247 )) || fail 'systemd 247 or later is required for credentials.'
[[ -e /sys/fs/cgroup/system.slice/cgroup.kill ]] || fail 'Missing cgroup.kill. Linux 5.14+ with unified cgroup v2 is required.'

pi=$2 node=$3
group=$(id -gn "$account")
IFS=: read -r _ _ _ _ _ home _ < <(getent passwd "$account") || fail 'Could not look up your home directory.'
[[ $group =~ $simple_name && $home =~ $simple_path && $pi =~ $simple_path && $node =~ $simple_path ]] || \
  fail 'Pi, Node, and your home directory must use absolute paths without spaces or quotes.'
node_dir=${node%/*}
service_path="${node_dir:-/}:/usr/local/bin:/usr/bin:/bin"
version=$(cd "$home" && runuser -u "$account" -- env HOME="$home" PATH="$service_path" "$pi" --version) || \
  fail 'Could not run your existing Pi with your Node installation.'
if [[ ! $version =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || (( 10#${BASH_REMATCH[1]} < 1 || (10#${BASH_REMATCH[1]} == 1 && 10#${BASH_REMATCH[2]} < 10) )); then
  fail 'Pi 1.10.0 or later is required. Update Pi and rerun the installer.'
fi
sed -e "s#@USER@#$account#g" -e "s#@GROUP@#$group#g" -e "s#@HOME@#$home#g" \
  -e "s#@PATH@#$service_path#g" -e "s#@PI@#$pi#g" "$stage/picogram.service" > "$stage/unit"
# verify checks ExecStart even on first install, before the binary exists.
chmod 0755 "$stage/picogram-$arch"
sed "s#^ExecStart=/usr/local/bin/picogram #ExecStart=$stage/picogram-$arch #" "$stage/unit" > "$stage/$service"
systemd-analyze verify "$stage/$service" || fail 'Service validation failed. Picogram has not been replaced.'

printf 'Picogram · setup for %s (Pi %s)\n' "$account" "$version"
if [[ ! -s $config/allowed-users || ! -s $config/telegram-token ]]; then
  terminal
  telegram_settings
fi
# Preserve absolute paths, including Pi/Node installed outside the service PATH.
head -n "$((payload - 2))" -- "$0" | sed -e "s#@UPDATE_PI@#$pi#g" -e "s#@UPDATE_NODE@#$node#g" > "$stage/setup"

wait_for_idle

cwd=/var/lib/picogram/cwd
if [[ ! -d $cwd ]]; then
  install -d -o "$account" -g "$group" -m 0700 "$cwd"
fi

install -d -m 0755 -- "${manager%/*}"
install -m 0755 "$stage/setup" "$manager"
# Also loaded by picogram login, which needs only the OAuth providers.
cat > "$stage/summaries.js" <<'JS'
import { randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import { realpath, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { Type } from "typebox";
import { convertToLlm } from "@earendil-works/pi-coding-agent";
import { builtinProviders } from "@earendil-works/pi-ai/providers/all";

function accountId(token) {
  try {
    const claims = JSON.parse(Buffer.from(token.split(".")[1], "base64url"));
    return claims["https://api.openai.com/auth"]?.chatgpt_account_id;
  } catch {}
}

function codexAccounts(pi) {
  const codex = builtinProviders().find(p => p.id === "openai-codex");
  const oauth = codex.auth.oauth;
  const accounts = (process.env.PICOGRAM_ACCOUNTS || "").split(",").filter(Boolean);
  const backups = accounts.filter(id => id !== codex.id);
  if (!backups.length) return;
  if (process.env.PICOGRAM_LOGIN) {
    pi.on("session_start", (_, ctx) => ctx.ui.setEditorText("/login " + process.env.PICOGRAM_LOGIN));
  }
  // Login slots, not duplicate models. Pi stores and refreshes each independently.
  for (const id of backups) {
    pi.registerProvider({
      ...codex, id, name: id, auth: { oauth: { ...oauth, name: id } },
      getModels: () => [], getAllModels: () => [],
    });
  }
  if (!process.env.PICOGRAM_OUTPUT_DIR) return;

  let registry;
  pi.on("session_start", (_, ctx) => { registry = ctx.modelRegistry; });
  const limits = new Map();
  async function exhausted(id, token) {
    const cached = limits.get(id);
    if (cached?.until > Date.now()) return cached.full;
    try {
      const headers = { Authorization: "Bearer " + token };
      const account = accountId(token);
      if (account) headers["ChatGPT-Account-Id"] = account;
      const res = await fetch("https://chatgpt.com/backend-api/wham/usage", {
        headers, redirect: "error", signal: AbortSignal.timeout(4000),
      });
      if (!res.ok) return false;
      const { rate_limit: limit } = await res.json();
      const windows = [limit.primary_window, limit.secondary_window].filter(w => w?.reset_at * 1000 > Date.now());
      const full = limit.limit_reached === true || windows.some(w => w.used_percent >= 100);
      const until = Math.min(Date.now() + 15000, ...windows.map(w => w.reset_at * 1000));
      limits.set(id, { full, until });
      return full;
    } catch { return false; } // An unknown quota isn't a reason to switch.
  }

  // Select credentials at request time without changing the session's model or replaying a prompt.
  async function toAuth(credential) {
    const primary = await oauth.toAuth(credential);
    if (!registry || !backups.some(provider => registry.hasConfiguredAuth({ provider }))) return primary;
    for (const id of accounts) {
      const token = id === codex.id ? primary.apiKey : await registry.getApiKeyForProvider(id);
      if (token && !await exhausted(id, token)) return { apiKey: token };
    }
    return primary;
  }
  pi.registerProvider({ ...codex, auth: { oauth: { ...oauth, toAuth } } });
}

export default function (pi) {
  codexAccounts(pi);
  if (!process.env.PICOGRAM_OUTPUT_DIR) return;
  const path = process.env.PICOGRAM_SOUL;
  let soul;
  if (path) {
    try { soul = readFileSync(path, "utf8").trim(); } catch {} // Optional.
  }
  if (soul) {
    const identity = `Who you are (from ${path}; edit only when explicitly asked):\n${soul}\n\n` +
      "Technical work changes what you do, not who you are. Keep your own vocabulary, phrasing and tone throughout, including activity labels, progress updates, answer titles, explanations and final replies.\n\n";
    pi.on("before_agent_start", ({ systemPrompt, systemPromptOptions: options }, ctx) => {
      const opening = "You are a coding assistant running inside pi, a coding agent harness.";
      if (!options?.customPrompt && options?.forceSystemPrompt === undefined) {
        if (systemPrompt.startsWith(opening)) {
          systemPrompt = "You work inside Pi, a coding agent harness." + systemPrompt.slice(opening.length);
        } else {
          ctx.ui.setStatus("picogram-soul-fallback", "Default identity unchanged");
        }
      }
      return { systemPrompt: identity + systemPrompt };
    });
  }

  pi.registerTool({
    name: "picogram_image",
    label: "Generating image",
    description: "Generate an image with ChatGPT and save it for automatic Telegram delivery.",
    promptGuidelines: [
      "For requests to draw or generate an image, use picogram_image unless the user requests SVG, code or another method. If it fails, explain the error instead of substituting a scripted drawing or another provider.",
    ],
    parameters: Type.Object({ prompt: Type.String({ minLength: 1 }) }),
    async execute(callId, { prompt }, signal, onUpdate, ctx) {
      const token = await ctx.modelRegistry.getApiKeyForProvider("openai-codex");
      const account = accountId(token);
      if (!account) throw new Error("Sign in to ChatGPT with /login openai-codex in Pi to generate images.");

      const dir = await realpath(process.env.PICOGRAM_OUTPUT_DIR);
      const response = await fetch("https://chatgpt.com/backend-api/codex/images/generations", {
        method: "POST", redirect: "error", signal,
        headers: {
          Authorization: "Bearer " + token, "ChatGPT-Account-Id": account,
          "Content-Type": "application/json", Accept: "application/json", originator: "pi",
        },
        body: JSON.stringify({ model: "gpt-image-2", prompt, background: "auto", quality: "auto", size: "auto" }),
      });
      if (!response.ok) {
        await response.body?.cancel();
        throw new Error("ChatGPT image generation failed (HTTP " + response.status + ").");
      }
      const data = (await response.json()).data?.[0]?.b64_json;
      if (typeof data !== "string" || !data.startsWith("iVBORw0KGgo")) {
        throw new Error("ChatGPT returned no PNG image.");
      }
      signal?.throwIfAborted();
      const name = "image-" + randomUUID().slice(0, 8) + ".png";
      await writeFile(join(dir, name), data, { encoding: "base64", flag: "wx", mode: 0o600 });
      return { content: [{ type: "text", text: name + " saved for Telegram delivery." }], details: { name } };
    },
  });

  // Generate without running tools or adding a user/assistant turn. Picogram
  // owns session selection and submits the editor text to a fresh Pi process.
  pi.registerCommand("picogram-handoff", {
    description: "Prepare a continuation for Picogram",
    async handler(args, ctx) {
      const messages = ctx.sessionManager.buildSessionProjection().messages.filter(m => m.role !== "system");
      if (!messages.length || !ctx.model) return;
      const leaf = ctx.sessionManager.getLeafId();
      const instructions = args.trim();
      let request = "Write only the prompt I'd type to resume my current request in a fresh session. Lead with the next unfinished step. Be concise, but include context that helps the next agent make the right decisions or avoid repeating work. Skip unrelated history, standing instructions and optional follow-ups. If blocked or done, say so instead of inventing work.";
      if (instructions) request += "\n\nAdditional instructions for the continuation prompt (do not perform the task now):\n" + instructions;
      const reasoning = pi.getThinkingLevel();
      const responses = ["openai-responses", "openai-codex-responses", "azure-openai-responses"].includes(ctx.model.api);
      const stream = ctx.modelRegistry.streamSimple(ctx.model, {
        systemPrompt: ctx.getSystemPrompt(),
        messages: [...convertToLlm(messages), { role: "user", content: [{ type: "text", text: request }], timestamp: Date.now() }],
      }, { reasoning, reasoningSummary: responses && reasoning !== "off" ? "detailed" : undefined,
        signal: ctx.signal, cacheRetention: "none", sessionId: randomUUID() });
      // Responses streams public summary deltas. For other APIs only accept
      // explicitly labeled summary parts, filtered by Picogram as in normal turns.
      const sent = new Set();
      const thinking = data => ctx.ui.setEditorText("handoff-thinking:" + JSON.stringify(data));
      function finish(block, index) {
        if (block?.type !== "thinking" || block.redacted || sent.has(index) || !block.thinkingSignature) return;
        // Never copy encrypted replay data into the editor RPC.
        let item;
        try { item = JSON.parse(block.thinkingSignature); } catch { return; }
        if (!Array.isArray(item) && item?.type !== "reasoning") return;
        sent.add(index);
        thinking({ index, signature: JSON.stringify(item, ["type", "summary", "text"]) });
      }
      // Reserve room for Telegram's live header.
      let remaining = 32768 - 128;
      for await (const event of stream) {
        const index = event.contentIndex;
        if (responses && event.type === "thinking_delta" && !event.partial?.content[index]?.redacted) {
          thinking({ index, delta: event.delta });
        } else if (event.type === "thinking_end") {
          finish(event.partial?.content[index], index);
        }
        if (event.type !== "text_delta" || !event.delta) continue;
        remaining -= Array.from(event.delta).length;
        if (remaining >= 0) ctx.ui.setEditorText("handoff-delta:" + event.delta);
      }
      const response = await stream.result();
      if (response.stopReason !== "stop" || ctx.sessionManager.getLeafId() !== leaf) return;
      response.content.forEach(finish);
      const prompt = response.content.filter(c => c.type === "text").map(c => c.text).join("\n").trim();
      if (!prompt) return;
      const handoff = { prompt, cost: response.usage.cost.total };
      pi.appendEntry("fresh-handoff", { ...handoff, request, generatedAt: new Date().toISOString() });
      ctx.ui.setEditorText(JSON.stringify(handoff));
    },
  });
  pi.on("before_provider_request", ({ payload }, ctx) => {
    if (ctx.model?.api !== "openai-codex-responses" || ctx.thinkingLevel === "off") return;
    const reasoning = payload?.reasoning;
    if (reasoning?.summary === "auto" && reasoning.effort !== "none") {
      return { ...payload, reasoning: { ...reasoning, summary: "detailed" } };
    }
  });
}
JS
install -m 0644 "$stage/summaries.js" "${manager%/*}/summaries.js"
install -m 0755 "$stage/picogram-$arch" /usr/local/bin/picogram
install -m 0644 "$stage/unit" "/etc/systemd/system/$service"
systemctl enable "$service" || fail 'Could not enable Picogram. The service was not restarted.'
restart
printf '\nPicogram @VERSION@ is running. Send a message to your Telegram bot.\nRun picogram any time to view or change settings.\n'
exit 0
