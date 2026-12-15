#!/usr/bin/env bash
# The release builder appends a gzip payload. The installed menu is just this header.
set +x
set -euo pipefail
umask 077

fail() { printf 'Picogram: %s\n' "$*" >&2; exit 1; }
manager=/usr/local/libexec/picogram/setup
case "${1:-}" in
  --help|-h)
    printf '%s\n' 'Install or update: bash picogram.sh' 'After installing, run picogram to view or change settings.'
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
{ exec 3<>/dev/tty; } 2>/dev/null || fail 'Run in a terminal (use ssh -t for a remote command).'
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
unit_dir=/etc/systemd/system/picogram.service.d
root_unit=$unit_dir/50-picogram-admin.conf
root_rule=/etc/sudoers.d/99-picogram-admin
root_entry="$account ALL=(root) NOPASSWD: ALL"
[[ ! -f $root_rule || $(<"$root_rule") == "$root_entry" ]] || fail 'The existing Picogram sudo rule does not match this account.'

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

root_commands() {
  local answer tmp hint='y/n, Enter to keep current'
  if [[ $1 == setup ]]; then hint='y/N'; fi
  printf 'Allow Pi to run commands as root? [%s] ' "$hint" >&3
  IFS= read -r answer <&3
  if [[ -z $answer && $1 == setup ]]; then answer=n; fi
  case "$answer" in
    y|Y|yes|YES)
      printf 'This gives every process run by %s passwordless sudo, including Pi.\n' "$account" >&3
      printf 'Type YES to confirm: ' >&3
      IFS= read -r answer <&3
      [[ $answer == YES ]] || { printf 'Root access unchanged.\n' >&3; return; }
      tmp=$(mktemp)
      printf '%s\n' "$root_entry" > "$tmp"
      if ! visudo -cf "$tmp" >/dev/null; then
        rm -f -- "$tmp"
        fail 'Could not validate the sudo rule.'
      fi
      install -d -m 0755 "$unit_dir"
      printf '[Service]\nNoNewPrivileges=no\n' | install -m 0644 /dev/stdin "$root_unit"
      install -m 0440 "$tmp" "$root_rule"
      rm -f -- "$tmp"
      ;;
    n|N|no|NO)
      rm -f -- "$root_rule" "$root_unit"
      ;;
    *) printf 'Root access unchanged.\n' >&3; return ;;
  esac
  if [[ $1 == manage ]]; then
    restart
    if [[ $(root_status) == *'outside Picogram'* ]]; then
      printf 'Custom sudo or systemd settings still permit root commands. Those files were not changed.\n' >&3
    fi
  fi
}

restart() {
  systemctl daemon-reload || fail 'Could not reload systemd. Picogram was not restarted.'
  systemctl restart "$service" && systemctl is-active --quiet "$service" || \
    fail 'Picogram restart failed. Run sudo journalctl -u picogram -n 30.'
}

# Report manual service/sudo overrides without removing anything they own.
root_status() {
  if [[ $(systemctl show -p NoNewPrivileges --value "$service" 2>/dev/null || true) == no ]] &&
     runuser -u "$account" -- sudo -kn -u root -- /usr/bin/id -u </dev/null >/dev/null 2>&1; then
    if [[ -f $root_rule && -f $root_unit ]]; then printf 'On'; else printf 'On (configured outside Picogram)'; fi
  elif [[ -f $root_rule ]]; then
    printf 'Configured but blocked (check sudo and systemd settings)'
  else
    printf 'Off'
  fi
}

if [[ $1 == --manage ]]; then
  while :; do
    state=$(systemctl is-active "$service" || true)
    ids=$(<"$config/allowed-users")
    token_status=missing
    [[ ! -s $config/telegram-token ]] || token_status=configured
    printf '\nPicogram @VERSION@ · %s (%s)\nTelegram IDs: %s\nBot token: %s\nRoot commands: %s\n\n' "$account" "$state" "$ids" "$token_status" "$(root_status)" >&3
    printf '1) Edit Telegram settings\n2) Change root access\n3) Show recent logs\n4) Display settings\nEnter) Exit\n> ' >&3
    IFS= read -r choice <&3 || exit 0
    case "$choice" in
      1) telegram_settings; restart ;;
      2) root_commands manage ;;
      3) journalctl -u "$service" -n 30 --no-pager >&3 ;;
      4) display_settings ;;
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
  telegram_settings
  if [[ -z $installed_user ]]; then root_commands setup; fi
fi
head -n "$((payload - 2))" -- "$0" > "$stage/setup"

# Keep the normal worker between jobs until the installer exits.
queue=/var/lib/picogram/state/queue
if [[ -d $queue ]]; then
  command -v flock >/dev/null || fail 'Install flock (util-linux) before updating.'
  exec 9<"$queue"
  if ! flock -n 9; then
    printf 'Waiting for the current job and reply to finish. Ctrl+C cancels the update.\n'
    flock 9
  fi
fi

cwd=/var/lib/picogram/cwd
if [[ ! -d $cwd ]]; then
  install -d -o "$account" -g "$group" -m 0700 "$cwd"
fi

install -d -m 0755 -- "${manager%/*}"
install -m 0755 "$stage/setup" "$manager"
install -m 0755 "$stage/picogram-$arch" /usr/local/bin/picogram
install -m 0644 "$stage/unit" "/etc/systemd/system/$service"
systemctl enable "$service" || fail 'Could not enable Picogram. The service was not restarted.'
restart
printf '\nPicogram @VERSION@ is running. Send a message to your Telegram bot.\nRun picogram any time to view or change settings.\n'
exit 0
