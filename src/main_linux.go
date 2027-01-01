package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "dev"
var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

type shared struct {
	root, cwd, pi string
	timeout       time.Duration
	users         map[int64]*gateway
	tg            *telegram
	quota         quotaCache
	mu            sync.Mutex
	cursor        cursor
	evict         chan struct{} // Only the most recently parked Pi stays warm.
}

// Each allowed user has a serial task worker. The poller and control lane
// share the same durable queue and cursor but never own a Pi process.
type gateway struct {
	*shared
	cage         string
	fallback     bool // Also retire queued jobs from revoked users.
	wake         chan struct{}
	activeSeq    string
	activeDraft  int64
	activePrompt bool // Text can steer throughout a prompt, including while streaming.
	stop         context.CancelFunc
	idle         <-chan *rpc // Owned by the serial task worker.
}

const setup = "/usr/local/libexec/picogram/setup"

func updateCommand(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "--", setup, "--update")
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	return cmd
}

const cliHelp = `Usage: picogram [command]

Interactive:
  picogram                          Open settings and logs
  picogram login [priority name]    Open Pi to manage logins or add a backup

Non-interactive:
  picogram swap <a> <b>             Exchange account priorities for future jobs
  picogram update                   Queue an update (restart waits for replies)
  picogram -v, --version            Show installed version
  picogram -h, --help               Show this help

Priority 0 is primary. See /usage in Telegram for current priorities.`

func usageError(message string) {
	fmt.Fprintln(os.Stderr, message)
	fmt.Fprintln(os.Stderr, cliHelp)
	os.Exit(2)
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help") {
		fmt.Println(cliHelp)
		return
	}
	if len(os.Args) == 2 && (os.Args[1] == "-v" || os.Args[1] == "--version") {
		fmt.Println("Picogram", version)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "swap" {
		if len(os.Args) != 4 {
			usageError("Expected two priorities, e.g. picogram swap 0 1.")
		}
		if err := swapAccounts(os.Args[2], os.Args[3]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "login" {
		_, backups := codexAccounts()
		if len(os.Args) != 2 {
			id := "chatgpt-" + strings.Join(os.Args[2:], "-")
			if len(os.Args) != 4 || strings.Contains(os.Args[2], "-") || !backupID.MatchString(id) {
				usageError("Expected a positive priority and name, e.g. picogram login 1 farzher.")
			}
			for _, existing := range backups {
				if strings.HasPrefix(existing, "chatgpt-"+os.Args[2]+"-") {
					log.Fatalf("Priority already used by %s. Run picogram login and /logout first.", existing)
				}
			}
			backups = append(backups, id)
			os.Setenv("PICOGRAM_LOGIN", id)
		}
		os.Setenv("PICOGRAM_ACCOUNTS", strings.Join(backups, ","))
		pi, err := exec.LookPath("pi")
		if err != nil {
			log.Fatal(err)
		}
		log.Fatal(syscall.Exec(pi, []string{"pi", "-e", filepath.Join(filepath.Dir(setup), "summaries.js")}, os.Environ()))
	}
	if len(os.Args) == 2 && os.Args[1] == "update" {
		cmd := updateCommand(context.Background())
		if e := syscall.Exec(cmd.Path, cmd.Args, cmd.Env); e != nil {
			log.Fatalf("queue Picogram update: %v", e)
		}
	}
	if len(os.Args) == 1 {
		if e := syscall.Exec("/bin/bash", []string{"bash", setup}, os.Environ()); e != nil {
			log.Fatalf("open Picogram settings: %v", e)
		}
	}
	log.SetFlags(log.LstdFlags | log.LUTC)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	syscall.Umask(0077)
	g := &gateway{shared: &shared{}}
	var tokenFile, allowed, allowedFile string
	flag.StringVar(&g.root, "state", "./state", "private persistent state directory")
	flag.StringVar(&g.cwd, "cwd", ".", "Pi working directory")
	flag.StringVar(&g.pi, "pi", "pi", "Pi executable (no arguments)")
	flag.StringVar(&allowed, "allow", "", "comma-separated Telegram user IDs")
	flag.StringVar(&allowedFile, "allow-file", "", "file containing comma-separated Telegram user IDs")
	flag.StringVar(&tokenFile, "token-file", filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "telegram-token"), "file containing the bot token")
	flag.DurationVar(&g.timeout, "task-timeout", 0, "maximum time for a Pi task (0 disables the limit)")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, cliHelp) }
	flag.Parse()
	if flag.NArg() != 0 {
		usageError("Unknown command or invalid arguments.")
	}
	if g.timeout < 0 {
		return errors.New("invalid arguments")
	}
	if allowedFile != "" {
		if allowed != "" {
			return errors.New("use either -allow or -allow-file, not both")
		}
		b, err := os.ReadFile(allowedFile)
		if err != nil {
			return errors.New("can't read Telegram user IDs")
		}
		allowed = strings.TrimSpace(string(b))
	}
	g.users = make(map[int64]*gateway)
	for _, s := range strings.Split(allowed, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || id <= 0 {
			return errors.New("allowlist must contain positive Telegram user IDs")
		}
		if g.users[id] == nil {
			g.users[id] = &gateway{shared: g.shared, fallback: len(g.users) == 0}
		}
	}
	f, err := os.Open(tokenFile)
	if err != nil {
		return errors.New("can't open Telegram token file")
	}
	b, err := io.ReadAll(io.LimitReader(f, 257))
	f.Close()
	token := strings.TrimSpace(string(b))
	if err != nil || len(b) > 256 || !tokenPattern.MatchString(token) {
		return errors.New("invalid Telegram token file")
	}
	g.tg = newTelegram(token)
	if g.root, err = filepath.Abs(g.root); err != nil {
		return err
	}
	if g.cwd, err = filepath.Abs(g.cwd); err != nil {
		return err
	}
	if info, e := os.Stat(g.cwd); e != nil || !info.IsDir() {
		return errors.New("invalid Pi working directory")
	}
	if g.pi, err = exec.LookPath(g.pi); err != nil {
		return errors.New("Pi executable missing from PATH")
	}
	if g.pi, err = filepath.Abs(g.pi); err != nil {
		return err
	}
	for _, d := range []string{g.root, g.queue(0), g.queue(1), g.path("failed"), g.path("users")} {
		if err = mkdir(d); err != nil {
			return err
		}
	}
	lock, err := os.OpenFile(g.path("lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("state directory already locked")
	}
	if err = g.prepareCage(); err != nil {
		return fmt.Errorf("Pi cgroup setup (run under systemd with Delegate=yes): %w", err)
	}
	if err = optional(g.path("cursor.json"), &g.cursor); err != nil {
		return err
	}
	for i := range 2 {
		if err = os.RemoveAll(filepath.Join(g.queue(i), ".trash")); err != nil {
			return err
		}
		if err = os.RemoveAll(filepath.Join(g.queue(i), ".incoming")); err != nil {
			return err
		}
	}
	if err = g.recoverReceipt(); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	errs := make(chan error, 2+len(g.users))
	g.wake = make(chan struct{}, 1)
	for id, user := range g.users {
		user.cage = filepath.Join(g.cage, strconv.FormatInt(id, 10))
		user.wake = make(chan struct{}, 1)
		go func() { errs <- user.worker(ctx, 0) }()
	}
	go func() { errs <- g.worker(ctx, 1) }()
	go func() { errs <- g.poll(ctx) }()
	log.Print("ready")
	// Stop on the first exit, then join all workers and the poller.
	err = <-errs
	cancel()
	for range 1 + len(g.users) {
		if e := <-errs; err == nil || errors.Is(err, context.Canceled) {
			err = e
		}
	}
	for _, user := range g.users {
		if _, e := user.takePi("", ""); e != nil {
			return e
		}
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (g *gateway) path(s string) string { return filepath.Join(g.root, s) }
func (g *gateway) queue(i int) string {
	if i == 1 {
		return g.path("control")
	}
	return g.path("queue")
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
