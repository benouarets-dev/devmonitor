package adapters

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/benouarets-dev/devmonitor/internal/procs"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

//go:embed pi/devmonitor.ts
var piTemplate string

//go:embed opencode/devmonitor.js
var opencodeTemplate string

// PiPlaceholder is replaced by the devmonitor binary path in the Pi extension.
const PiPlaceholder = "__DEVMONITOR__"

// ours matches commands devmonitor wrote: `<binary> adapter <agent>` and the old Python
// entry `bin/devmonitor-adapter`.
var ours = regexp.MustCompile(`devmonitor(-adapter|[^\s'"/\\]*'?\s+adapter\s)`)

// IsOurs reports whether a command (or a JSON rendering of a hook group) is a devmonitor
// adapter entry.
func IsOurs(text string) bool { return ours.MatchString(text) }

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ResolveBinary returns configured, or the path of the running executable when it is empty.
func ResolveBinary(configured string) string {
	if configured != "" {
		return configured
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			return real
		}
		return exe
	}
	return "devmonitor"
}

// Command is the hook command an agent runs: `<binary> adapter <agent>`, shell-quoted.
func Command(binary, agent string) string {
	return procs.ShellQuote(binary) + " adapter " + agent
}

func claudeStyle(binary, agent string, events []string, timeout int, asyncOK bool) map[string]any {
	hooks := map[string]any{}
	for _, e := range events {
		h := map[string]any{"type": "command", "command": Command(binary, agent), "timeout": timeout}
		if asyncOK && e != "Stop" {
			h["async"] = true
		}
		hooks[e] = []any{map[string]any{"hooks": []any{h}}}
	}
	return hooks
}

// mergeHooksKey removes our groups from data["hooks"], drops emptied events and appends ours.
func mergeHooksKey(data map[string]any, ourGroups map[string]any) error {
	raw, ok := data["hooks"]
	if !ok || raw == nil {
		raw = map[string]any{}
		data["hooks"] = raw
	}
	hooks, ok := raw.(map[string]any)
	if !ok {
		return errors.New(`"hooks" is not a JSON object`)
	}
	for event, groups := range hooks {
		list, ok := groups.([]any)
		if !ok {
			continue
		}
		kept := []any{}
		for _, g := range list {
			if !IsOurs(jsonText(g)) {
				kept = append(kept, g)
			}
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	for event, groups := range ourGroups {
		existing, _ := hooks[event].([]any)
		hooks[event] = append(existing, groups.([]any)...)
	}
	return nil
}

// Target is the project file of an agent's adapter, relative to the project.
func Target(agent string) (string, bool) {
	t, ok := map[string]string{"codex": ".codex/hooks.json", "gemini": ".gemini/settings.json",
		"droid": ".factory/settings.local.json", "kiro": ".kiro/hooks/devmonitor.json",
		"antigravity": ".agents/hooks.json", "pi": ".pi/extensions/devmonitor.ts",
		"opencode": ".opencode/plugins/devmonitor.js"}[agent]
	return t, ok
}

func encode(v any) string {
	b, _ := store.Encode(v)
	return string(b)
}

func decodeObject(current string) (map[string]any, error) {
	if strings.TrimSpace(current) == "" {
		return map[string]any{}, nil
	}
	v, err := ParsePayloadStrict([]byte(current))
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

// ParsePayloadStrict decodes JSON with int64/float64 numbers, keeping non-object values.
func ParsePayloadStrict(raw []byte) (any, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return store.Normalize(v), nil
}

// RenderTarget returns the new content of the agent's project file, merged with current
// (empty when the file does not exist). Foreign entries stay.
func RenderTarget(agent, current, binary string) (string, error) {
	switch agent {
	case "pi", "opencode":
		quoted, _ := json.Marshal(binary)
		template := piTemplate
		if agent == "opencode" {
			template = opencodeTemplate
		}
		return strings.ReplaceAll(template, PiPlaceholder, strings.Trim(string(quoted), `"`)), nil
	case "kiro":
		var hooks []any
		for _, t := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse",
			"PermissionRequest", "Stop", "SessionEnd"} {
			hooks = append(hooks, map[string]any{"name": "devmonitor " + t, "trigger": t,
				"action": map[string]any{"type": "command", "command": Command(binary, agent)}, "timeout": 10})
		}
		return encode(map[string]any{"version": "v1", "hooks": hooks}), nil
	}
	data, err := decodeObject(current)
	if err != nil {
		return "", err
	}
	var groups map[string]any
	switch agent {
	case "codex":
		groups = claudeStyle(binary, agent, ClaudeShaped["codex"].Natives(), 10, true)
	case "droid":
		groups = claudeStyle(binary, agent, ClaudeShaped["droid"].Natives(), 10, false)
	case "gemini":
		groups = claudeStyle(binary, agent, append(ClaudeShaped["gemini"].Natives(), "Notification"), 10000, false)
	case "antigravity":
		for k, v := range data {
			if IsOurs(jsonText(v)) {
				delete(data, k)
			}
		}
		group := map[string]any{"enabled": true}
		for _, e := range Antigravity.Natives() {
			h := map[string]any{"type": "command", "command": Command(binary, agent), "timeout": 10}
			if strings.Contains(e, "Tool") {
				group[e] = []any{map[string]any{"matcher": ".*", "hooks": []any{h}}}
			} else {
				group[e] = []any{h}
			}
		}
		data["devmonitor"] = group
		return encode(data), nil
	default:
		return "", fmt.Errorf("no project install for %s", agent)
	}
	if err := mergeHooksKey(data, groups); err != nil {
		return "", err
	}
	return encode(data), nil
}

func git(project string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", project}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Tracked reports whether git tracks rel in project.
func Tracked(project, rel string) bool {
	return git(project, "ls-files", "--error-unmatch", rel).Run() == nil
}

// EnsureIgnored adds rel to the repo's info/exclude (in the common git dir, so linked
// worktrees share it) unless git already ignores it. It never touches a tracked file.
// Returns a note, or "" when nothing changed.
func EnsureIgnored(project, rel string) (string, error) {
	if !exists(filepath.Join(project, ".git")) {
		return "", nil
	}
	if git(project, "check-ignore", "-q", rel).Run() == nil {
		return "", nil
	}
	out, err := git(project, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir in %s: %w", project, err)
	}
	common := strings.TrimSpace(string(out))
	if !filepath.IsAbs(common) {
		common = filepath.Join(project, common)
	}
	exclude := filepath.Join(common, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(exclude, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString("\n" + rel + "\n"); err != nil {
		return "", err
	}
	return fmt.Sprintf("added %s to %s", rel, exclude), nil
}

// Install writes one agent adapter into a project and git-excludes it. It returns a note,
// "" when the file is already current, or a "skipped ..." note when the file is tracked
// by git or cannot be merged.
func Install(project, agent, binary string, dryRun bool) (string, error) {
	rel, ok := Target(agent)
	if !ok {
		return "", fmt.Errorf("no project install for %s", agent)
	}
	path := filepath.Join(project, rel)
	if exists(filepath.Join(project, ".git")) && Tracked(project, rel) {
		return fmt.Sprintf("skipped %s: tracked by git (add the devmonitor hooks by hand)", path), nil
	}
	current := ""
	if b, err := os.ReadFile(path); err == nil {
		current = string(b)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	text, err := RenderTarget(agent, current, binary)
	if err != nil {
		return fmt.Sprintf("skipped %s: %v", path, err), nil
	}
	if text == current {
		return "", nil
	}
	if dryRun {
		return "would write " + path, nil
	}
	if _, err := store.WriteBytes(path, []byte(text), false); err != nil {
		return "", err
	}
	if _, err := EnsureIgnored(project, rel); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s adapter: %s", agent, path), nil
}

// Uninstall removes devmonitor's entries (or its whole file for kiro, pi and opencode) from a
// project. Returns a note, or "" when there was nothing to remove.
func Uninstall(project, agent string) (string, error) {
	rel, ok := Target(agent)
	if !ok {
		return "", fmt.Errorf("no project install for %s", agent)
	}
	path := filepath.Join(project, rel)
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	whole := agent == "kiro" || agent == "pi" || agent == "opencode"
	if (agent == "pi" || agent == "opencode") && !strings.Contains(string(b), "devmonitor adapter for") {
		return "", nil
	}
	if agent != "pi" && agent != "opencode" && !IsOurs(string(b)) {
		return "", nil
	}
	if whole {
		if err := os.Remove(path); err != nil {
			return "", err
		}
		return "removed " + path, nil
	}
	data, err := decodeObject(string(b))
	if err != nil {
		return "", err
	}
	if agent == "antigravity" {
		delete(data, "devmonitor")
	} else {
		if err := mergeHooksKey(data, nil); err != nil {
			return "", err
		}
		if h, _ := data["hooks"].(map[string]any); len(h) == 0 {
			delete(data, "hooks")
		}
	}
	if len(data) > 0 {
		if _, err := store.WriteJSON(path, data, false); err != nil {
			return "", err
		}
	} else if err := os.Remove(path); err != nil {
		return "", err
	}
	return "removed devmonitor from " + path, nil
}

// HermesSnippet is the ~/.hermes/config.yaml block for Hermes, which has no project config.
func HermesSnippet(binary string) string {
	var lines []string
	for _, e := range Hermes.Natives() {
		lines = append(lines, fmt.Sprintf("  %s:\n    - command: %q\n      timeout: 10", e, Command(binary, "hermes")))
	}
	return "# ~/.hermes/config.yaml (merge into an existing hooks: block)\nhooks:\n" + strings.Join(lines, "\n") +
		"\n# then approve once in Hermes, or pre-approve in ~/.hermes/shell-hooks-allowlist.json\n"
}
