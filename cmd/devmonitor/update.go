package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/engine"
	"github.com/benouarets-dev/devmonitor/internal/install"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

func init() { extraCommands["update"] = cmdUpdate }

// installedBinary is where install.sh puts the binary and where hooks call it.
func installedBinary(cfg *config.Config) string {
	if cfg.Binary != "" {
		return cfg.Binary
	}
	return filepath.Join(home(), ".local", "lib", "devmonitor", "devmonitor")
}

func git(args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", repoDir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// cmdUpdate pulls the checkout, builds the new binary and lets it apply itself:
// update [--check] [--force]; update --post OLD runs in the new binary.
func cmdUpdate(cfg *config.Config, raw []string, _ int64) int {
	a := parseArgs(raw, []string{"post"}, []string{"check", "force"}, nil)
	if len(a.errors) > 0 {
		fmt.Fprintln(os.Stderr, "usage: devmonitor update [--check] [--force]")
		return 2
	}
	if repoDir == "" {
		fmt.Fprintln(os.Stderr, "devmonitor update: this binary does not know its checkout; run update.sh")
		return 1
	}
	if old := a.str("post"); old != "" {
		return updatePost(cfg, old)
	}
	if out, _ := git("status", "--porcelain", "--untracked-files=no"); out != "" {
		fmt.Printf("%s has local changes; commit or stash them, then update again\n", repoDir)
		return 1
	}
	branch, _ := git("rev-parse", "--abbrev-ref", "HEAD")
	upstream, _ := git("rev-parse", "--abbrev-ref", "@{u}")
	if upstream == "" || branch != upstream[strings.Index(upstream, "/")+1:] {
		fmt.Printf("%s is on %q without a matching upstream; update the default branch only\n", repoDir, branch)
		return 1
	}
	old, _ := git("rev-parse", "HEAD")
	if _, err := git("fetch", "-q"); err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor update: git fetch failed")
		return 1
	}
	count, _ := git("rev-list", "--count", "HEAD..@{u}")
	behind := count != "" && count != "0"
	if a.bools["check"] {
		if behind {
			fmt.Printf("%s new commit(s) on %s\n", count, upstream)
		} else {
			fmt.Println("up to date")
		}
		return 0
	}
	if !behind && !a.bools["force"] {
		fmt.Printf("devmonitor is up to date (%s)\n", pyval.Cut(old, 7))
		return 0
	}
	if behind {
		if _, err := git("pull", "-q", "--ff-only"); err != nil {
			fmt.Fprintln(os.Stderr, "devmonitor update: git pull --ff-only failed")
			return 1
		}
	}
	target := installedBinary(cfg)
	build := exec.Command(filepath.Join(repoDir, "scripts", "build.sh"), target)
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor update: build failed; the old binary stays")
		return 1
	}
	next := exec.Command(target, "update", "--post", old)
	next.Stdout, next.Stderr, next.Stdin = os.Stdout, os.Stderr, os.Stdin
	if err := next.Run(); err != nil {
		return 1
	}
	return 0
}

func updatePost(cfg *config.Config, old string) int {
	newRev, _ := git("rev-parse", "HEAD")
	fmt.Printf("devmonitor %s -> %s\n", pyval.Cut(old, 7), pyval.Cut(newRev, 7))
	if log, _ := git("log", "--oneline", old+".."+newRev); log != "" {
		for _, line := range strings.Split(log, "\n") {
			fmt.Println("  " + line)
		}
	}
	cfg.Binary = installedBinary(cfg)
	relinkPath(cfg.Binary)
	if len(cfg.ProjectRoots) > 0 {
		cmdSync(cfg, nil)
	} else {
		fmt.Println("hooks: no project_roots, sync skipped")
	}
	darwin := install.IsMacOS()
	if _, err := os.Stat(install.ServicePath(home(), darwin)); err != nil {
		fmt.Println("service: not installed; restart a manually started `devmonitor run` yourself")
		return 0
	}
	before := startedOf(cfg)
	note, err := install.InstallService(install.ServiceOptions{Home: home(), Binary: cfg.Binary, StateDir: cfg.StateDir,
		Enable: darwin, Darwin: darwin, CheckPush: checkPush(cfg)})
	if err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor update:", err)
		return 1
	}
	if darwin {
		fmt.Println(note)
	} else {
		exec.Command("systemctl", "--user", "daemon-reload").Run()
		exec.Command("systemctl", "--user", "restart", "devmonitor.service").Run()
	}
	for i := 0; i < 20; i++ {
		time.Sleep(time.Second)
		if s := startedOf(cfg); s != "" && s != before {
			fmt.Printf("engine restarted with %s\n", pyval.Cut(newRev, 7))
			return 0
		}
	}
	fmt.Printf("engine did not come back: %s and check the log\n", install.RestartHint(darwin))
	return 1
}

func startedOf(cfg *config.Config) string {
	return pyval.Str(store.ReadMap(engine.HeartbeatPath(cfg))["started"])
}

// relinkPath points ~/.local/bin/devmonitor at the binary when it still points into the
// checkout (installs from the Python era link bin/devmonitor).
func relinkPath(bin string) {
	link := filepath.Join(home(), ".local", "bin", "devmonitor")
	dest, err := os.Readlink(link)
	if err != nil || dest == bin || !strings.HasPrefix(dest, repoDir+string(os.PathSeparator)) {
		return
	}
	tmp := link + ".new"
	os.Remove(tmp)
	if os.Symlink(bin, tmp) == nil && os.Rename(tmp, link) == nil {
		fmt.Printf("path: %s -> %s\n", link, bin)
	}
}
