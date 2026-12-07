package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/install"
	"github.com/benouarets-dev/devmonitor/internal/link"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/remote"
)

const installURL = "https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh"

// lanIP is this machine's address on the network of the default route (no packet is sent).
func lanIP() string {
	c, err := net.Dial("udp4", "10.255.255.255:1")
	if err != nil {
		h, _ := os.Hostname()
		return h
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// testLink opens one v2 link to the hub with the token and closes it again.
func testLink(pushURL, token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	c, err := link.Dial(ctx, remote.LinkURL(pushURL), h)
	if err != nil {
		if remote.BlockedByLocalNetwork(err) {
			return fmt.Errorf("%v (%s)", err, remote.LocalNetworkHint)
		}
		return err
	}
	c.Close(1000, "test", time.Second)
	return nil
}

func cmdRemote(cfg *config.Config, raw []string, _ int64) int {
	a := parseArgs(raw, []string{"port", "bind", "host", "project-root", "agent-adapters", "binary"}, []string{"new"}, nil)
	action := a.arg(0)
	actions := []string{"token", "receive", "push", "invite", "configure", "off", "status"}
	if len(a.errors) > 0 || action == "" {
		action = "status"
	}
	if !contains(actions, action) {
		fmt.Fprintln(os.Stderr, "usage: devmonitor remote token|receive|push|invite|configure|off|status")
		return 2
	}
	conf := config.Path()
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "devmonitor remote:", err)
		return 1
	}
	set := func(values map[string]any, order ...string) error { return setConfigKeys(conf, values, order) }
	switch action {
	case "token":
		if a.bools["new"] {
			if err := remote.WriteToken(cfg.TokenFile, remote.NewToken()); err != nil {
				return fail(err)
			}
		}
		t, err := remote.EnsureToken(cfg.TokenFile)
		if err != nil {
			return fail(err)
		}
		fmt.Println(t)
	case "receive":
		if _, err := remote.EnsureToken(cfg.TokenFile); err != nil {
			return fail(err)
		}
		port := int64(8791)
		if a.str("port") != "" {
			fmt.Sscan(a.str("port"), &port)
		}
		values := map[string]any{"receive_port": port}
		order := []string{"receive_port"}
		bind := cfg.ReceiveBind
		if b := a.str("bind"); b != "" {
			values["receive_bind"], bind = b, b
			order = append(order, "receive_bind")
		}
		if err := set(values, order...); err != nil {
			return fail(err)
		}
		fmt.Printf("%s: receiver on %s:%d\n", conf, bind, port)
		fmt.Println("restart the engine: " + install.RestartHint(install.IsMacOS()))
		fmt.Println("then `devmonitor remote invite` prints the install line for the other machines")
	case "push":
		url := a.arg(1)
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			fmt.Fprintln(os.Stderr, "usage: devmonitor remote push http://<dashboard-machine>:<port>")
			return 2
		}
		var token string
		if st, _ := os.Stdin.Stat(); st.Mode()&os.ModeCharDevice == 0 {
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			token = strings.TrimSpace(line)
		} else {
			fmt.Fprint(os.Stderr, "token: ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			token = strings.TrimSpace(line)
		}
		if token == "" {
			return fail(fmt.Errorf("no token given"))
		}
		if err := remote.WriteToken(cfg.TokenFile, token); err != nil {
			return fail(err)
		}
		values := map[string]any{"push_url": url}
		order := []string{"push_url"}
		if h := a.str("host"); h != "" {
			values["host"] = config.HostName(h)
			order = append(order, "host")
		}
		if err := set(values, order...); err != nil {
			return fail(err)
		}
		cfg, _ = config.Load()
		fmt.Printf("%s: linking as %s to %s, rendering into %s\n", conf, cfg.Host, url, cfg.TasksDir)
		if err := testLink(url, token); err != nil {
			fmt.Printf("test link: failed (%v)\n", err)
			return 1
		}
		fmt.Println("test link: ok")
		fmt.Println("restart the engine so it stays linked (devmonitor install service --enable)")
	case "configure":
		values := map[string]any{}
		var order []string
		if h := a.str("host"); h != "" {
			values["host"] = config.HostName(h)
			order = append(order, "host")
		}
		if b := a.str("binary"); b != "" {
			abs, _ := filepath.Abs(config.Expand(b))
			values["binary"] = abs
			order = append(order, "binary")
		}
		if roots := a.opts["project-root"]; len(roots) > 0 {
			var list []string
			for _, r := range roots {
				list = append(list, config.Expand(r))
			}
			values["project_roots"] = list
			order = append(order, "project_roots")
		}
		if a.has("agent-adapters") {
			v := a.str("agent-adapters")
			list := []string{}
			if v != "none" && v != "" {
				list = strings.Split(v, ",")
			}
			values["agent_adapters"] = list
			order = append(order, "agent_adapters")
		}
		if err := set(values, order...); err != nil {
			return fail(err)
		}
		var parts []string
		for _, k := range order {
			parts = append(parts, fmt.Sprintf("%s = %v", k, values[k]))
		}
		fmt.Printf("%s: %s\n", conf, strings.Join(parts, ", "))
	case "invite":
		token, err := remote.EnsureToken(cfg.TokenFile)
		if err != nil {
			return fail(err)
		}
		if cfg.ReceivePort == 0 {
			return fail(fmt.Errorf("this machine does not receive yet: devmonitor remote receive"))
		}
		ip := a.arg(1)
		if ip == "" {
			ip = lanIP()
		}
		fmt.Println("# run on the other machine (the token is a secret: share it only with your own machines)")
		fmt.Printf("curl -fsSL %s | bash -s -- --hub %s:%d --token %s\n", installURL, ip, cfg.ReceivePort, token)
	case "off":
		if err := set(map[string]any{"push_url": "", "receive_port": 0}, "push_url", "receive_port"); err != nil {
			return fail(err)
		}
		fmt.Printf("%s: push and receive switched off; restart the engine\n", conf)
	default:
		fmt.Printf("host     : %s\n", cfg.Host)
		fmt.Printf("push     : %s\n", orOff(cfg.PushURL))
		recv := "off"
		if cfg.ReceivePort != 0 {
			recv = fmt.Sprintf("%s:%d", cfg.ReceiveBind, cfg.ReceivePort)
		}
		fmt.Printf("receive  : %s\n", recv)
		missing := ""
		if remote.ReadToken(cfg.TokenFile) == "" {
			missing = "  (missing)"
		}
		fmt.Printf("token    : %s%s\n", cfg.TokenFile, missing)
		now := float64(time.Now().UnixMilli()) / 1000
		for _, h := range remote.Hosts(cfg) {
			age := now - pyval.Float(h["last_push"])
			state := "live"
			if age >= cfg.RemoteStaleAfter {
				state = "stale"
			}
			proto := pyval.Str(pyval.Or(h["protocol"], "v1"))
			fmt.Printf("  %s %s last push %d s ago  files:%d  from %s  %s\n", pad(pyval.Str(h["host"]), 24), pad(state, 5),
				int(age), pyval.Int(h["files"]), orQ(pyval.Str(h["client"])), proto)
		}
	}
	return 0
}

func orOff(s string) string {
	if s == "" {
		return "off"
	}
	return s
}
