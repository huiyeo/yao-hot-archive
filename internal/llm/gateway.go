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
	"sync"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

const (
	maxLLMResponseBytes int64 = 2 << 20 // 2 MiB safety cap per ADR-0003
	maxRetries                = 2
	retryBaseDelay            = 50 * time.Millisecond
)

var (
	// ErrBudgetTripped indicates the monthly USD hard limit has been reached (预算熔断).
	ErrBudgetTripped = errors.New("monthly budget circuit breaker tripped")
	// ErrModelNotConfigured indicates the requested model step lacks a base URL or model name.
	ErrModelNotConfigured = errors.New("model step is not configured")
	// ErrInvalidModelOutput indicates the model returned malformed JSON or violated output bounds.
	ErrInvalidModelOutput = errors.New("invalid model output")
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionRequest struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	Temperature    float64           `json:"temperature"`
	ResponseFormat map[string]string `json:"response_format,omitempty"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

// PrescreenDecision represents a single validated 预筛 verdict for one 关注领域.
type PrescreenDecision struct {
	InterestID int64
	Verdict    domain.PrescreenVerdict
	Reason     string
}

// ScoreDecision represents one independent blind-scoring result (0-100).
type ScoreDecision struct {
	Score  int
	Reason string
}

// WriteOutput represents the generated Chinese title, answer-first summary, and selection reason.
type WriteOutput struct {
	ZhTitle         string
	ZhSummary       string
	SelectionReason string
}

// Gateway encapsulates OpenAI-compatible model invocations, token billing,
// monthly budget circuit-breaker enforcement, and structured JSON validation.
type Gateway struct {
	httpClient *http.Client
	store      *store.Store
	clk        clock.Clock
	budgetMu   sync.Mutex
}

// NewGateway creates a Gateway bound to the shared external HTTP client and Clock seams.
func NewGateway(httpClient *http.Client, st *store.Store, clk clock.Clock) *Gateway {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Gateway{
		httpClient: httpClient,
		store:      st,
		clk:        clk,
	}
}

// Prescreen evaluates a 资料 against all provided per_item 关注领域 in one model call.
func (g *Gateway) Prescreen(ctx context.Context, mat domain.Material, interests []domain.Interest) ([]PrescreenDecision, error) {
	if len(interests) == 0 {
		return nil, nil
	}

	allowed := make(map[int64]struct{}, len(interests))
	for _, it := range interests {
		allowed[it.ID] = struct{}{}
	}

	msgs := buildPrescreenMessages(mat.Title, mat.Body, interests)
	raw, err := g.invokePaidChat(ctx, domain.ModelStepPrescreen, &mat.ID, nil, 1, 0.0, msgs)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Results []struct {
			InterestID int64  `json:"interest_id"`
			Verdict    string `json:"verdict"`
			Reason     string `json:"reason"`
		} `json:"results"`
	}
	if err := unmarshalModelJSON(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: prescreen json: %v", ErrInvalidModelOutput, err)
	}

	byID := make(map[int64]PrescreenDecision, len(interests))
	for _, r := range parsed.Results {
		if _, ok := allowed[r.InterestID]; !ok {
			continue // Ignore injected/unknown interest IDs.
		}
		v := domain.PrescreenVerdict(strings.ToUpper(strings.TrimSpace(r.Verdict)))
		if !v.Valid() {
			v = domain.PrescreenUnknown
		}
		byID[r.InterestID] = PrescreenDecision{
			InterestID: r.InterestID,
			Verdict:    v,
			Reason:     strings.TrimSpace(r.Reason),
		}
	}

	out := make([]PrescreenDecision, 0, len(interests))
	for _, it := range interests {
		if dec, ok := byID[it.ID]; ok {
			out = append(out, dec)
		} else {
			out = append(out, PrescreenDecision{
				InterestID: it.ID,
				Verdict:    domain.PrescreenUnknown,
				Reason:     "预筛未返回明确结论",
			})
		}
	}
	return out, nil
}

// ScoreBlind executes one independent blind-scoring call for a (资料, 关注领域) pair.
// Notice the signature strictly omits source name, source tier, threshold, and URL.
func (g *Gateway) ScoreBlind(
	ctx context.Context,
	materialID, interestID int64,
	interestName, selectionPrompt, title, body string,
	attempt int,
) (ScoreDecision, error) {
	msgs := buildBlindScoreMessages(interestName, selectionPrompt, title, body)
	raw, err := g.invokePaidChat(ctx, domain.ModelStepScore, &materialID, &interestID, attempt, 0.2, msgs)
	if err != nil {
		return ScoreDecision{}, err
	}

	var parsed struct {
		Score  *int   `json:"score"`
		Reason string `json:"reason"`
	}
	if err := unmarshalModelJSON(raw, &parsed); err != nil {
		return ScoreDecision{}, fmt.Errorf("%w: score json: %v", ErrInvalidModelOutput, err)
	}
	if parsed.Score == nil || *parsed.Score < 0 || *parsed.Score > 100 {
		return ScoreDecision{}, fmt.Errorf("%w: score out of [0,100]", ErrInvalidModelOutput)
	}
	return ScoreDecision{
		Score:  *parsed.Score,
		Reason: strings.TrimSpace(parsed.Reason),
	}, nil
}

// WriteChinese generates the self-contained Chinese title, answer-first summary, and selection reason.
func (g *Gateway) WriteChinese(
	ctx context.Context,
	materialID, interestID int64,
	interestName, selectionPrompt, title, body string,
) (WriteOutput, error) {
	msgs := buildChineseWriteMessages(interestName, selectionPrompt, title, body)
	raw, err := g.invokePaidChat(ctx, domain.ModelStepWrite, &materialID, &interestID, 1, 0.2, msgs)
	if err != nil {
		return WriteOutput{}, err
	}

	var parsed struct {
		ZhTitle         string `json:"zh_title"`
		ZhSummary       string `json:"zh_summary"`
		SelectionReason string `json:"selection_reason"`
	}
	if err := unmarshalModelJSON(raw, &parsed); err != nil {
		return WriteOutput{}, fmt.Errorf("%w: write json: %v", ErrInvalidModelOutput, err)
	}
	out := WriteOutput{
		ZhTitle:         strings.TrimSpace(parsed.ZhTitle),
		ZhSummary:       strings.TrimSpace(parsed.ZhSummary),
		SelectionReason: strings.TrimSpace(parsed.SelectionReason),
	}
	if out.ZhTitle == "" || out.ZhSummary == "" || out.SelectionReason == "" {
		return WriteOutput{}, fmt.Errorf("%w: write output missing required fields", ErrInvalidModelOutput)
	}
	return out, nil
}

func (g *Gateway) invokePaidChat(
	ctx context.Context,
	step domain.ModelStep,
	materialID, interestID *int64,
	attempt int,
	temperature float64,
	messages []chatMessage,
) (string, error) {
	g.budgetMu.Lock()
	defer g.budgetMu.Unlock()

	cfg, err := g.store.GetModelConfig(ctx, step)
	if err != nil {
		return "", err
	}
	if !cfg.Ready() {
		return "", fmt.Errorf("%w: %s", ErrModelNotConfigured, step)
	}

	now := g.clk.Now()
	budget, err := g.store.GetBudgetStatus(ctx, now)
	if err != nil {
		return "", err
	}
	if budget.Tripped {
		return "", ErrBudgetTripped
	}

	endpoint := buildCompletionsEndpoint(cfg.BaseURL)
	reqPayload := chatCompletionRequest{
		Model:          cfg.Model,
		Messages:       messages,
		Temperature:    temperature,
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	var reqBuf bytes.Buffer
	enc := json.NewEncoder(&reqBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(reqPayload); err != nil {
		return "", fmt.Errorf("marshal chat request: %w", err)
	}
	reqBody := bytes.TrimSpace(reqBuf.Bytes())

	chatResp, err := g.doChatWithRetry(ctx, endpoint, cfg.APIKey, reqBody)
	if err != nil {
		return "", err
	}

	inTok := chatResp.Usage.PromptTokens
	outTok := chatResp.Usage.CompletionTokens
	costUSD := (float64(inTok)*cfg.InputPricePer1M + float64(outTok)*cfg.OutputPricePer1M) / 1_000_000.0

	if _, err := g.store.RecordModelUsage(ctx, domain.ModelUsageLog{
		MaterialID:   materialID,
		InterestID:   interestID,
		Step:         step,
		Attempt:      attempt,
		Model:        cfg.Model,
		InputTokens:  inTok,
		OutputTokens: outTok,
		CostUSD:      costUSD,
	}, g.clk.Now()); err != nil {
		return "", err
	}

	if len(chatResp.Choices) == 0 {
		return "", fmt.Errorf("%w: empty choices", ErrInvalidModelOutput)
	}
	return chatResp.Choices[0].Message.Content, nil
}

func (g *Gateway) doChatWithRetry(ctx context.Context, endpoint, apiKey string, reqBody []byte) (chatCompletionResponse, error) {
	var lastErr error
	for try := 0; try <= maxRetries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return chatCompletionResponse{}, ctx.Err()
			case <-time.After(retryBaseDelay * time.Duration(1<<(try-1))):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
		if err != nil {
			return chatCompletionResponse{}, fmt.Errorf("build llm request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}

		resp, err := g.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("call llm endpoint: %w", err)
			continue
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseBytes+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("read llm response: %w", readErr)
			continue
		}
		if int64(len(raw)) > maxLLMResponseBytes {
			return chatCompletionResponse{}, errors.New("llm response exceeds max size limit")
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("llm upstream status %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return chatCompletionResponse{}, fmt.Errorf("llm status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}

		var parsed chatCompletionResponse
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return chatCompletionResponse{}, fmt.Errorf("%w: decode openai envelope: %v", ErrInvalidModelOutput, err)
		}
		return parsed, nil
	}
	return chatCompletionResponse{}, lastErr
}

func buildCompletionsEndpoint(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed
	}
	return trimmed + "/chat/completions"
}

func unmarshalModelJSON(raw string, dst any) error {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if err := json.Unmarshal([]byte(s), dst); err == nil {
		return nil
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return json.Unmarshal([]byte(s[start:end+1]), dst)
	}
	return errors.New("no valid JSON object found")
}
