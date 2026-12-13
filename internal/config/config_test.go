package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookupMap(values map[string]string) LookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestParseDotEnvCommentsQuotesAndMultiline(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# comment",
		"PLAIN=value # inline comment",
		"SINGLE='keep  spaces # not comment'",
		`DOUBLE="line1\nline2 \"quoted\""`,
		`MULTI="first`,
		`second"`,
		`WINPATH="C:\repo\new\key.pem"`,
		"export EXPORTED=ok",
		"EMPTY=",
	}, "\n"))
	env, err := parseDotEnv(raw)
	if err != nil {
		t.Fatalf("parseDotEnv: %v", err)
	}
	if env["PLAIN"] != "value" {
		t.Errorf("PLAIN = %q", env["PLAIN"])
	}
	if env["SINGLE"] != "keep  spaces # not comment" {
		t.Errorf("SINGLE = %q", env["SINGLE"])
	}
	if env["DOUBLE"] != "line1\nline2 \"quoted\"" {
		t.Errorf("DOUBLE = %q", env["DOUBLE"])
	}
	if env["MULTI"] != "first\nsecond" {
		t.Errorf("MULTI = %q", env["MULTI"])
	}
	if env["WINPATH"] != `C:\repo\new\key.pem` {
		t.Errorf("WINPATH = %q", env["WINPATH"])
	}
	if env["EXPORTED"] != "ok" || env["EMPTY"] != "" {
		t.Errorf("exported/empty parsed incorrectly: %#v", env)
	}
}

func TestLoadDefaultsAndLegacyFallback(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"NCM_SOURCE_PLAYLIST_ID=legacy-source",
		"TARGET_PLAYLIST_ID=target",
		"LLM_API_KEY=alpha",
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadWithEnv(envFile, lookupMap(map[string]string{}))
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if cfg.SourcePlaylistID != "legacy-source" {
		t.Fatalf("legacy source fallback = %q", cfg.SourcePlaylistID)
	}
	if cfg.TargetPlaylistID != "target" {
		t.Fatalf("target = %q", cfg.TargetPlaylistID)
	}
	if cfg.DBPath != DefaultDBPath {
		t.Fatalf("DBPath = %q, want %q", cfg.DBPath, DefaultDBPath)
	}
	if cfg.TargetNamePrefix != DefaultTargetPrefix {
		t.Fatalf("TargetNamePrefix = %q", cfg.TargetNamePrefix)
	}
	if cfg.NodeBin != DefaultNodeBin {
		t.Fatalf("NodeBin = %q", cfg.NodeBin)
	}
	if cfg.LLMAPIKey != "alpha" {
		t.Fatalf("LLMAPIKey not loaded")
	}
}

func TestProcessEnvWinsAndNewNamesWin(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"SOURCE_PLAYLIST_ID=file-source",
		"DB_PATH=file.db",
		"LLM_API_KEY=fileAlpha",
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"SOURCE_PLAYLIST_ID": "process-source",
		"DB_PATH":            "process.db",
		"NCM_CLI_ENTRY":      `C:\ncm\index.js`,
		"NODE_BIN":           "node22",
		"LLM_API_KEY":        "processAlpha",
	}
	cfg, err := LoadWithEnv(envFile, lookupMap(env))
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if cfg.SourcePlaylistID != "process-source" || cfg.DBPath != "process.db" {
		t.Fatalf("process env did not win: %#v", cfg)
	}
	if cfg.NCMCLIEntry != `C:\ncm\index.js` || cfg.NodeBin != "node22" {
		t.Fatalf("ncm cli config = %q / %q", cfg.NCMCLIEntry, cfg.NodeBin)
	}
	if cfg.LLMAPIKey != "processAlpha" {
		t.Fatalf("LLMAPIKey = %q", cfg.LLMAPIKey)
	}
}

func TestSensitiveValuesAreRedacted(t *testing.T) {
	llmValue := strings.Repeat("l", 20)
	appValue := strings.Repeat("a", 20)
	cfg := &Config{
		LLMAPIKey:    llmValue,
		NCMAppSecret: appValue,
	}
	values := cfg.Redacted()
	for key, value := range values {
		if strings.Contains(value, llmValue) || strings.Contains(value, appValue) {
			t.Fatalf("%s leaked secret: %q", key, value)
		}
	}
	if values["LLM_API_KEY"] == "" {
		t.Fatal("configured secret should be shown as masked, not empty")
	}
	if MaskSecret("short") != "********" {
		t.Fatalf("short secret mask = %q", MaskSecret("short"))
	}
}

func TestMissingExplicitEnvFileFails(t *testing.T) {
	_, err := LoadWithEnv(filepath.Join(t.TempDir(), "missing.env"), lookupMap(map[string]string{}))
	if err == nil {
		t.Fatal("显式指定不存在的 env 文件应报错")
	}
}

func TestLLMTimeoutAndCooldownDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"LLM_TIMEOUT_SECONDS=45",
		"COOLDOWN_DAYS=7",
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithEnv(envFile, lookupMap(map[string]string{}))
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if cfg.LLMTimeout != 45*time.Second || cfg.CooldownDays != 7 {
		t.Fatalf("timeout/cooldown = %v/%d", cfg.LLMTimeout, cfg.CooldownDays)
	}

	if err := os.WriteFile(envFile, []byte("LLM_TIMEOUT_SECONDS=abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithEnv(envFile, lookupMap(map[string]string{})); err == nil {
		t.Fatal("invalid LLM_TIMEOUT_SECONDS should fail")
	}
	if err := os.WriteFile(envFile, []byte("COOLDOWN_DAYS=-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithEnv(envFile, lookupMap(map[string]string{})); err == nil {
		t.Fatal("negative COOLDOWN_DAYS should fail")
	}
}
