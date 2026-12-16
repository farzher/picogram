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

type gateway struct {
	root, cwd, pi, cage string
	timeout             time.Duration
	users               map[int64]bool
	tg                  *telegram
	mu                  sync.Mutex
	cursor              cursor
	wake                [2]chan struct{}
	activeUser          int64
	activeSeq           string
	activePrompt        bool // Text can steer throughout a prompt, including while streaming.
	stop                context.CancelFunc
	idle                <-chan *rpc // Owned by the serial task worker.
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("Picogram", version)
		return
	}
	if len(os.Args) == 1 {
		const setup = "/usr/local/libexec/picogram/setup"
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
	var g gateway
	var tokenFile, allowed, allowedFile string
	flag.StringVar(&g.root, "state", "./state", "private persistent state directory")
	flag.StringVar(&g.cwd, "cwd", ".", "Pi working directory")
	flag.StringVar(&g.pi, "pi", "pi", "Pi executable (no arguments)")
	flag.StringVar(&allowed, "allow", "", "comma-separated Telegram user IDs")
	flag.StringVar(&allowedFile, "allow-file", "", "file containing comma-separated Telegram user IDs")
	flag.StringVar(&tokenFile, "token-file", filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "telegram-token"), "file containing the bot token")
	flag.DurationVar(&g.timeout, "task-timeout", 30*time.Minute, "maximum time for a Pi task")
	flag.Parse()
	if flag.NArg() != 0 || g.timeout <= 0 {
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
	g.users = make(map[int64]bool)
	for _, s := range strings.Split(allowed, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || id <= 0 {
			return errors.New("allowlist must contain positive Telegram user IDs")
		}
		g.users[id] = true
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
	for i := range g.wake {
		g.wake[i] = make(chan struct{}, 1)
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
	errs := make(chan error, 1+len(g.wake))
	go func() { errs <- g.poll(ctx) }()
	for lane := range g.wake {
		go func() { errs <- g.worker(ctx, lane) }()
	}
	log.Print("ready")
	// Stop on the first exit, then wait for both workers and the poller.
	err = <-errs
	cancel()
	for range g.wake {
		if e := <-errs; err == nil || errors.Is(err, context.Canceled) {
			err = e
		}
	}
	if _, e := g.takePi("", ""); e != nil {
		return e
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
