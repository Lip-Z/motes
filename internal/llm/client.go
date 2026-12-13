package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultTimeout      = 120 * time.Second
	DefaultMaxRetries   = 2
	DefaultRetryBackoff = 500 * time.Millisecond
)

// Response 是一次成功的 JSON 对话响应。
type Response struct {
	Content          string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	Model            string
}

// APIError 表示上游返回的非 2xx 响应。Body 已脱敏并截断。
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	if e == nil {
		return "LLM 请求失败"
	}
	body := strings.TrimSpace(e.Body)
	if body == "" {
		return fmt.Sprintf("LLM 返回 HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("LLM 返回 HTTP %d: %s", e.StatusCode, body)
}

// Client 调用 OpenAI 兼容的 /chat/completions 接口。
type Client struct {
	BaseURL      string
	APIKey       string
	HTTPClient   *http.Client
	Timeout      time.Duration
	MaxRetries   int
	RetryBackoff time.Duration
}

func NewClient(baseURL, apiKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		BaseURL:      baseURL,
		APIKey:       apiKey,
		Timeout:      timeout,
		MaxRetries:   DefaultMaxRetries,
		RetryBackoff: DefaultRetryBackoff,
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Temperature    float64         `json:"temperature"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

// ChatJSON 请求结构化 JSON。上游不支持 response_format 时自动降级重试一次。
func (c *Client) ChatJSON(ctx context.Context, model, systemPrompt, userPrompt string, temperature float64) (*Response, error) {
	if c == nil {
		return nil, fmt.Errorf("LLM 客户端未初始化")
	}
	endpoint, err := normalizeEndpoint(c.BaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("LLM 模型不能为空")
	}

	httpClient := c.httpClient()
	useJSONFormat := true
	retries := 0
	backoff := c.RetryBackoff
	if backoff <= 0 {
		backoff = DefaultRetryBackoff
	}
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	for {
		payload := chatRequest{
			Model: model,
			Messages: []chatMessage{
				{Role: "system", Content: systemPrompt},
				{Role: "user", Content: userPrompt},
			},
			Temperature: temperature,
		}
		if useJSONFormat {
			payload.ResponseFormat = &responseFormat{Type: "json_object"}
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("序列化 LLM 请求失败: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("创建 LLM 请求失败: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.TrimSpace(c.APIKey) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.APIKey))
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if retries < maxRetries {
				retries++
				if err := sleepContext(ctx, backoff*time.Duration(1<<(retries-1))); err != nil {
					return nil, err
				}
				continue
			}
			return nil, fmt.Errorf("LLM 网络请求失败: %w", c.redactError(err))
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			if retries < maxRetries {
				retries++
				if err := sleepContext(ctx, backoff*time.Duration(1<<(retries-1))); err != nil {
					return nil, err
				}
				continue
			}
			return nil, fmt.Errorf("读取 LLM 响应失败: %w", c.redactError(readErr))
		}

		if resp.StatusCode == http.StatusBadRequest && useJSONFormat {
			useJSONFormat = false
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			apiErr := c.apiError(resp.StatusCode, respBody)
			if retries < maxRetries {
				retries++
				if err := sleepContext(ctx, backoff*time.Duration(1<<(retries-1))); err != nil {
					return nil, err
				}
				continue
			}
			return nil, apiErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, c.apiError(resp.StatusCode, respBody)
		}

		var parsed chatResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return nil, fmt.Errorf("解析 LLM 响应失败: %w", c.redactError(err))
		}
		if len(parsed.Choices) == 0 {
			return nil, fmt.Errorf("LLM 响应缺少 choices")
		}
		content, err := extractJSONContent(parsed.Choices[0].Message.Content)
		if err != nil {
			return nil, fmt.Errorf("LLM 内容不是有效 JSON: %w", c.redactError(err))
		}
		responseModel := strings.TrimSpace(parsed.Model)
		if responseModel == "" {
			responseModel = model
		}
		return &Response{
			Content:          content,
			PromptTokens:     parsed.Usage.PromptTokens,
			CompletionTokens: parsed.Usage.CompletionTokens,
			TotalTokens:      parsed.Usage.TotalTokens,
			Model:            responseModel,
		}, nil
	}
}

func (c *Client) httpClient() *http.Client {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if c.HTTPClient == nil {
		return &http.Client{Timeout: timeout}
	}
	clone := *c.HTTPClient
	clone.Timeout = timeout
	return &clone
}

func (c *Client) apiError(status int, body []byte) *APIError {
	text := strings.TrimSpace(string(body))
	if len(text) > 2048 {
		text = text[:2048] + "...(已截断)"
	}
	text = c.redact(text)
	return &APIError{StatusCode: status, Body: text}
}

func (c *Client) redactError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(c.redact(err.Error()))
}

func (c *Client) redact(text string) string {
	key := strings.TrimSpace(c.APIKey)
	if key == "" {
		return text
	}
	return strings.ReplaceAll(text, key, MaskSecret(key))
}

// MaskSecret 与 config.MaskSecret 保持同样的展示规则。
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

func normalizeEndpoint(raw string) (string, error) {
	base := strings.TrimSpace(raw)
	if base == "" {
		return "", fmt.Errorf("LLM_BASE_URL 未配置")
	}
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(strings.ToLower(base), "/chat/completions") {
		return base, nil
	}
	return base + "/chat/completions", nil
}

// extractJSONContent 接受纯 JSON 或 ```json ... ``` 代码块。
func extractJSONContent(content string) (string, error) {
	text := strings.TrimSpace(strings.TrimPrefix(content, "\ufeff"))
	if text == "" {
		return "", fmt.Errorf("空响应")
	}
	if strings.HasPrefix(text, "```") {
		if newline := strings.IndexByte(text, '\n'); newline >= 0 {
			text = text[newline+1:]
		} else {
			text = strings.TrimPrefix(text, "```")
		}
		text = strings.TrimSpace(text)
		text = strings.TrimSuffix(text, "```")
		text = strings.TrimSpace(text)
	}
	if json.Valid([]byte(text)) {
		return text, nil
	}
	for i := 0; i < len(text); i++ {
		if text[i] != '{' && text[i] != '[' {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(text[i:]))
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			continue
		}
		offset := decoder.InputOffset()
		if offset <= 0 {
			continue
		}
		candidate := strings.TrimSpace(text[i : i+int(offset)])
		if json.Valid([]byte(candidate)) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("未找到 JSON 对象")
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
