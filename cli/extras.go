package cli

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
)

//go:embed assets/smallcloud.schema.json
var configSchemaJSON string

// progressOut receives human-readable stage lines. It defaults to stderr so
// stdout stays machine-parseable JSON; tests may swap it for a buffer.
var progressOut io.Writer = os.Stderr

// openBrowser launches url in the system browser. Swap in tests.
var openBrowser = func(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Run()
}

func stage(name string) {
	fmt.Fprintf(progressOut, "==> %s\n", name)
}

func runOpen(args []string, stdout io.Writer) error {
	dir := "."
	printOnly := false
	for _, a := range args {
		switch {
		case a == "--print":
			printOnly = true
		case !strings.HasPrefix(a, "-"):
			dir = a
		}
	}
	cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
	if err != nil {
		return err
	}
	url := "https://" + cfg.App.Domain
	if !printOnly {
		if err := openBrowser(url); err != nil {
			return fmt.Errorf("open browser for %s: %w", url, err)
		}
	}
	return writeJSON(stdout, map[string]string{"opened": url})
}

type appCostLine struct {
	OrgID         string  `json:"org_id"`
	AppName       string  `json:"app_name"`
	CurrentUSD    float64 `json:"current_usd"`
	MaxMonthlyUSD float64 `json:"max_monthly_usd"`
	Pct           float64 `json:"pct"`
	Status        string  `json:"status"`
	Halted        bool    `json:"halted"`
}

func runCosts(apps []daemon.AppStatus, stdout io.Writer) error {
	lines := make([]appCostLine, 0, len(apps))
	orgs := map[string]*daemon.OrgSpendSummary{}
	for _, a := range apps {
		b := a.Budget
		pct := 0.0
		if b.MaxMonthlyUSD > 0 {
			pct = b.CurrentUSD / b.MaxMonthlyUSD * 100
		}
		lines = append(lines, appCostLine{
			OrgID:         b.OrgID,
			AppName:       b.AppName,
			CurrentUSD:    b.CurrentUSD,
			MaxMonthlyUSD: b.MaxMonthlyUSD,
			Pct:           pct,
			Status:        string(b.Status),
			Halted:        b.Halted,
		})
		o, ok := orgs[b.OrgID]
		if !ok {
			o = &daemon.OrgSpendSummary{OrgID: b.OrgID}
			orgs[b.OrgID] = o
		}
		o.TotalSpendUSD += b.CurrentUSD
		o.MaxMonthlyUSD += b.MaxMonthlyUSD
		o.AppCount++
		if b.Halted {
			o.HaltedApps++
		}
	}
	orgIDs := make([]string, 0, len(orgs))
	for id := range orgs {
		orgIDs = append(orgIDs, id)
	}
	sort.Strings(orgIDs)
	orgSummaries := make([]daemon.OrgSpendSummary, 0, len(orgIDs))
	for _, id := range orgIDs {
		o := orgs[id]
		o.Exceeded = o.TotalSpendUSD > o.MaxMonthlyUSD
		orgSummaries = append(orgSummaries, *o)
	}
	return writeJSON(stdout, map[string]any{
		"apps": lines,
		"orgs": orgSummaries,
		"note": "spend is a metered estimate, not billing data",
	})
}

func runConfig(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: smallcloud config <lint|schema> [dir]")
	}
	switch args[0] {
	case "lint":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		path := filepath.Join(dir, "smallcloud.toml")
		if _, err := config.LoadFile(path); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		return writeJSON(stdout, map[string]any{"valid": true, "path": path})
	case "schema":
		_, err := io.WriteString(stdout, configSchemaJSON)
		return err
	default:
		return fmt.Errorf("unknown config subcommand %q (expected lint or schema)", args[0])
	}
}

const bashCompletion = `# smallcloud bash completion — source this file or drop it in
# /etc/bash_completion.d/ or ~/.local/share/bash-completion/completions/
_smallcloud() {
    local cur prev cmds
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"
    cmds="init doctor package deploy rollback status budget org-quota meter rollover list ps destroy events logs canary canary-reconcile prune verify-snapshot backup restore-bundle nodes serve open costs config completion version eval"
    if [[ "$prev" == "smallcloud" ]]; then
        COMPREPLY=( $(compgen -W "$cmds" -- "$cur") )
        return 0
    fi
    case "$prev" in
        config)     COMPREPLY=( $(compgen -W "lint schema" -- "$cur") ) ;;
        completion) COMPREPLY=( $(compgen -W "bash zsh fish" -- "$cur") ) ;;
        init)       COMPREPLY=( $(compgen -W "--force --template=fastapi --template=node --template=go" -- "$cur") ) ;;
        doctor)     COMPREPLY=( $(compgen -W "--live --caddy --daemon" -- "$cur") ) ;;
        open)       COMPREPLY=( $(compgen -W "--print" -- "$cur") ) ;;
        *)          COMPREPLY=( $(compgen -f -- "$cur") ) ;;
    esac
}
complete -F _smallcloud smallcloud
`

const zshCompletion = `#compdef smallcloud
# smallcloud zsh completion — place on $fpath as _smallcloud
_smallcloud() {
    local -a cmds
    cmds=(init doctor package deploy rollback status budget org-quota meter rollover list ps destroy events logs canary canary-reconcile prune verify-snapshot backup restore-bundle nodes serve open costs config completion version eval)
    if (( CURRENT == 2 )); then
        _describe 'command' cmds
        return
    fi
    case "${words[2]}" in
        config)     compadd lint schema ;;
        completion) compadd bash zsh fish ;;
        init)       compadd -- --force '--template=[fastapi|node|go]' ;;
        doctor)     compadd -- --live --caddy --daemon ;;
        open)       compadd -- --print ;;
        *)          _files ;;
    esac
}
_smallcloud "$@"
`

const fishCompletion = `# smallcloud fish completion — place in ~/.config/fish/completions/smallcloud.fish
set -l cmds init doctor package deploy rollback status budget org-quota meter rollover list ps destroy events logs canary canary-reconcile prune verify-snapshot backup restore-bundle nodes serve open costs config completion version eval
complete -c smallcloud -n "not __fish_seen_subcommand_from $cmds" -a "$cmds"
complete -c smallcloud -n "__fish_seen_subcommand_from config" -a "lint schema"
complete -c smallcloud -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
complete -c smallcloud -n "__fish_seen_subcommand_from init" -l force
complete -c smallcloud -n "__fish_seen_subcommand_from init" -l template -a "fastapi node go"
complete -c smallcloud -n "__fish_seen_subcommand_from doctor" -l live -l caddy -l daemon
complete -c smallcloud -n "__fish_seen_subcommand_from open" -l print
`

func runCompletion(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: smallcloud completion <bash|zsh|fish>")
	}
	var script string
	switch args[0] {
	case "bash":
		script = bashCompletion
	case "zsh":
		script = zshCompletion
	case "fish":
		script = fishCompletion
	default:
		return fmt.Errorf("unsupported shell %q (expected bash, zsh, or fish)", args[0])
	}
	_, err := io.WriteString(stdout, script)
	return err
}

// writeEnvExample emits <dir>/.env.example documenting the app's [env] keys
// with blanked values so real secrets are never written by the tool.
func writeEnvExample(dir string, env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# Generated by `smallcloud deploy` from [env] in smallcloud.toml.\n")
	b.WriteString("# Copy to .env and fill in real values — never commit .env.\n\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=\n", k)
	}
	path := filepath.Join(dir, ".env.example")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}
