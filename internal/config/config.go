package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultDBPath       = "data/motes.db"
	DefaultTargetPrefix = "Motes"
	DefaultNodeBin      = "node"
	DefaultLLMTimeout   = 120 * time.Second
	DefaultCooldownDays = 14
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Config struct {
	SourcePlaylistID string
	TargetPlaylistID string
	TargetNamePrefix string

	DBPath string

	NCMCLIEntry string
	NodeBin     string

	LLMBaseURL     string
	LLMAPIKey      string
	LLMEnrichModel string
	LLMCurateModel string
	LLMTimeout     time.Duration
	CooldownDays   int

	NCMAppID     string
	NCMAppSecret string

	EnvFile string
}

type LookupEnv func(string) (string, bool)

func Load(envFile string) (*Config, error) {
	return LoadWithEnv(envFile, os.LookupEnv)
}

func LoadWithEnv(envFile string, lookup LookupEnv) (*Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}

	explicit := strings.TrimSpace(envFile) != ""
	if !explicit {
		if v, ok := lookup("NCM_ENV_FILE"); ok && strings.TrimSpace(v) != "" {
			envFile = strings.TrimSpace(v)
			explicit = true
		} else {
			envFile = ".env"
		}
	}

	fileEnv := map[string]string{}
	if data, err := os.ReadFile(envFile); err == nil {
		parsed, parseErr := parseDotEnv(data)
		if parseErr != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", envFile, parseErr)
		}
		fileEnv = parsed
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取 %s 失败: %w", envFile, err)
	} else if explicit {
		return nil, fmt.Errorf("配置文件不存在: %s", envFile)
	}

	get := func(keys []string, fallback string) string {
		for _, key := range keys {
			if v, ok := lookup(key); ok {
				return strings.TrimSpace(v)
			}
			if v, ok := fileEnv[key]; ok {
				return strings.TrimSpace(v)
			}
		}
		return fallback
	}

	cfg := &Config{
		SourcePlaylistID: get([]string{"SOURCE_PLAYLIST_ID", "NCM_SOURCE_PLAYLIST_ID"}, ""),
		TargetPlaylistID: get([]string{"TARGET_PLAYLIST_ID", "NCM_TARGET_PLAYLIST_ID"}, ""),
		TargetNamePrefix: get([]string{"TARGET_NAME_PREFIX", "NCM_TARGET_NAME_PREFIX"}, DefaultTargetPrefix),
		DBPath:           get([]string{"DB_PATH", "NCM_DB_PATH"}, DefaultDBPath),
		NCMCLIEntry:      get([]string{"NCM_CLI_ENTRY"}, ""),
		NodeBin:          get([]string{"NODE_BIN"}, DefaultNodeBin),
		LLMBaseURL:       get([]string{"LLM_BASE_URL"}, ""),
		LLMAPIKey:        get([]string{"LLM_API_KEY"}, ""),
		LLMEnrichModel:   get([]string{"LLM_ENRICH_MODEL"}, ""),
		LLMCurateModel:   get([]string{"LLM_CURATE_MODEL"}, ""),
		LLMTimeout:       DefaultLLMTimeout,
		CooldownDays:     DefaultCooldownDays,
		NCMAppID:         get([]string{"NCM_APP_ID"}, ""),
		NCMAppSecret:     get([]string{"NCM_APP_SECRET"}, ""),
		EnvFile:          envFile,
	}

	if cfg.TargetNamePrefix == "" {
		cfg.TargetNamePrefix = DefaultTargetPrefix
	}
	if cfg.DBPath == "" {
		cfg.DBPath = DefaultDBPath
	}
	if cfg.NodeBin == "" {
		cfg.NodeBin = DefaultNodeBin
	}
	if raw := get([]string{"LLM_TIMEOUT_SECONDS"}, ""); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			return nil, fmt.Errorf("LLM_TIMEOUT_SECONDS 必须是正整数秒: %q", raw)
		}
		cfg.LLMTimeout = time.Duration(seconds) * time.Second
	}
	if raw := get([]string{"COOLDOWN_DAYS"}, ""); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 0 {
			return nil, fmt.Errorf("COOLDOWN_DAYS 必须是非负整数: %q", raw)
		}
		cfg.CooldownDays = days
	}
	return cfg, nil
}

func MaskSecret(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if len(value) <= 8 {
		return "********"
	}
	return value[:2] + "****" + value[len(value)-2:]
}

func (c *Config) Redacted() map[string]string {
	return map[string]string{
		"SOURCE_PLAYLIST_ID": c.SourcePlaylistID,
		"TARGET_PLAYLIST_ID": c.TargetPlaylistID,
		"TARGET_NAME_PREFIX": c.TargetNamePrefix,
		"DB_PATH":            c.DBPath,
		"NCM_CLI_ENTRY":      c.NCMCLIEntry,
		"NODE_BIN":           c.NodeBin,
		"LLM_BASE_URL":       c.LLMBaseURL,
		"LLM_API_KEY":        MaskSecret(c.LLMAPIKey),
		"LLM_ENRICH_MODEL":   c.LLMEnrichModel,
		"LLM_CURATE_MODEL":   c.LLMCurateModel,
		"LLM_TIMEOUT":        c.LLMTimeout.String(),
		"COOLDOWN_DAYS":      strconv.Itoa(c.CooldownDays),
		"NCM_APP_ID":         c.NCMAppID,
		"NCM_APP_SECRET":     MaskSecret(c.NCMAppSecret),
	}
}

func parseDotEnv(data []byte) (map[string]string, error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	lines := strings.Split(text, "\n")
	out := make(map[string]string)

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("第 %d 行不是 KEY=VALUE 格式", i+1)
		}
		key := strings.TrimSpace(line[:eq])
		if !envKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("第 %d 行变量名 %q 无效", i+1, key)
		}
		value := strings.TrimSpace(line[eq+1:])
		if value == "" {
			out[key] = ""
			continue
		}

		quote := value[0]
		if quote != '\'' && quote != '"' {
			out[key] = strings.TrimSpace(stripInlineComment(value))
			continue
		}

		var b strings.Builder
		segment := value[1:]
		for {
			idx := closingQuote(segment, quote)
			if idx >= 0 {
				b.WriteString(segment[:idx])
				trailing := strings.TrimSpace(segment[idx+1:])
				if trailing != "" && !strings.HasPrefix(trailing, "#") {
					return nil, fmt.Errorf("第 %d 行引号后存在多余内容", i+1)
				}
				break
			}
			b.WriteString(segment)
			if i+1 >= len(lines) {
				return nil, fmt.Errorf("第 %d 行引号未闭合", i+1)
			}
			i++
			b.WriteByte('\n')
			segment = strings.TrimSuffix(lines[i], "\r")
		}
		rawValue := b.String()
		if quote == '"' {
			rawValue = unescapeDoubleQuoted(rawValue)
		}
		out[key] = rawValue
	}
	return out, nil
}

func closingQuote(s string, quote byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && quote == '"' {
			i++
			continue
		}
		if s[i] == quote {
			return i
		}
	}
	return -1
}

func unescapeDoubleQuoted(s string) string {
	if looksLikeWindowsPath(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '\\':
			b.WriteByte('\\')
		case '"':
			b.WriteByte('"')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func looksLikeWindowsPath(s string) bool {
	if strings.HasPrefix(s, `\\`) {
		return true
	}
	return len(s) >= 3 &&
		((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
		s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}

func stripInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}
