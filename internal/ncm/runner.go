package ncm

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type Runner interface {
	Run(ctx context.Context, args ...string) (stdout []byte, stderr []byte, err error)
}

type ProcessRunner struct {
	NodeBin string
	EntryJS string
}

func NewProcessRunner(ctx context.Context, nodeBin, configuredEntry string) (*ProcessRunner, error) {
	if strings.TrimSpace(nodeBin) == "" {
		nodeBin = "node"
	}
	entry, err := ResolveEntry(ctx, configuredEntry)
	if err != nil {
		return nil, err
	}
	return &ProcessRunner{NodeBin: nodeBin, EntryJS: entry}, nil
}

func (r *ProcessRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if r == nil || strings.TrimSpace(r.EntryJS) == "" {
		return nil, nil, fmt.Errorf("ncm-cli 入口未配置")
	}
	nodeBin := strings.TrimSpace(r.NodeBin)
	if nodeBin == "" {
		nodeBin = "node"
	}
	fullArgs := append([]string{r.EntryJS}, args...)
	fullArgs = appendOutputJSON(fullArgs)

	cmd := exec.CommandContext(ctx, nodeBin, fullArgs...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "FORCE_COLOR=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func appendOutputJSON(args []string) []string {
	for i, arg := range args {
		if arg == "--output=json" {
			return args
		}
		if arg == "--output" && i+1 < len(args) && args[i+1] == "json" {
			return args
		}
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, args...)
	out = append(out, "--output", "json")
	return out
}

func ResolveEntry(ctx context.Context, configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		configured = strings.TrimSpace(os.Getenv("NCM_CLI_ENTRY"))
	}
	if configured != "" {
		if isRegularFile(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("NCM_CLI_ENTRY 指向的文件不存在: %s", configured)
	}

	var candidates []string
	if root, err := npmRootGlobal(ctx); err == nil {
		candidates = append(candidates, filepath.Join(root, "@music163", "ncm-cli", "dist", "index.js"))
	}
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "npm", "node_modules", "@music163", "ncm-cli", "dist", "index.js"))
	}

	seen := map[string]bool{}
	var tried []string
	for _, candidate := range candidates {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		tried = append(tried, candidate)
		if isRegularFile(candidate) {
			return candidate, nil
		}
	}
	if len(tried) == 0 {
		tried = append(tried, `npm root -g + @music163\ncm-cli\dist\index.js`)
	}
	return "", fmt.Errorf(
		"未找到 @music163/ncm-cli 入口，请先运行 npm install -g @music163/ncm-cli，或设置 NCM_CLI_ENTRY。已尝试: %s",
		strings.Join(tried, "; "),
	)
}

func npmRootGlobal(ctx context.Context) (string, error) {
	type invocation struct {
		name string
		args []string
	}
	invocations := []invocation{{name: "npm", args: []string{"root", "-g"}}}
	if runtime.GOOS == "windows" {
		invocations = append(invocations, invocation{name: "cmd", args: []string{"/c", "npm root -g"}})
	}

	var lastErr error
	for _, inv := range invocations {
		cmd := exec.CommandContext(ctx, inv.name, inv.args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("%s %s: %w %s", inv.name, strings.Join(inv.args, " "), err, strings.TrimSpace(stderr.String()))
			continue
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimSpace(lines[i])
			if line != "" {
				return line, nil
			}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("npm root -g 没有返回路径")
	}
	return "", lastErr
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
