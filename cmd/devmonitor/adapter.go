package main

import (
	"fmt"
	"os"

	"github.com/benouarets-dev/devmonitor/internal/adapters"
	"github.com/benouarets-dev/devmonitor/internal/agents"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/hook"
	"github.com/benouarets-dev/devmonitor/internal/mail"
)

func init() { extraCommands["adapter"] = cmdAdapter }

// cmdAdapter handles one native hook payload of another coding agent (stdin). It never
// fails the agent: errors go to hook.log, exit 0. For Codex and Droid a Stop with waiting
// peer messages prints a block decision that hands them to the agent.
func cmdAdapter(cfg *config.Config, raw []string, startedMs int64) (code int) {
	defer func() {
		if r := recover(); r != nil {
			hook.LogError(cfg, fmt.Errorf("adapter panic: %v", r), nil)
			code = 0
		}
	}()
	if len(raw) == 0 {
		return 0
	}
	agent := raw[0]
	input, err := readAll(os.Stdin)
	if err != nil {
		hook.LogError(cfg, err, nil)
		return 0
	}
	evs, payload, err := adapters.Events(agent, input)
	if err != nil {
		hook.LogError(cfg, err, nil)
		return 0
	}
	var out []byte
	for _, ev := range evs {
		key, err := agents.Handle(cfg, ev, startedMs)
		if err != nil {
			hook.LogError(cfg, err, nil)
			continue
		}
		if adapters.DeliversAtStop(ev, payload) {
			if msgs := mail.ReadInbox(cfg, key, true); len(msgs) > 0 {
				out = adapters.StopReply(mail.FormatMessages(msgs))
			}
		}
	}
	if len(out) > 0 {
		os.Stdout.Write(out)
		fmt.Println()
	}
	return 0
}
