// Package typesafe implements TypeSafe's System One evaluation protocol.
package typesafe

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/control/modelconfig/internal/judgmentapi"
)

const (
	DefaultBaseURL = "https://api.typesafe.ai/v1"
	DefaultModel   = "jev-1.13.0"
)

// Config selects a System One endpoint and model.
type Config = judgmentapi.Config

// Client evaluates typed questions with System One.
type Client struct{ transport *judgmentapi.Client }

// New builds a System One evaluator without making a network request.
func New(config Config) (*Client, error) {
	if strings.TrimSpace(config.BaseURL) == "" {
		config.BaseURL = DefaultBaseURL
	}
	if strings.TrimSpace(config.Model) == "" {
		config.Model = DefaultModel
	}
	client, err := judgmentapi.New(config)
	if err != nil {
		return nil, err
	}
	return &Client{transport: client}, nil
}

// Name returns the configured upstream model ID.
func (c *Client) Name() string { return c.transport.Name() }

// ProviderName identifies the provider for invocation accounting.
func (c *Client) ProviderName() string { return "typesafe" }

// HTTPError reports a service failure without exposing provider bodies or
// credentials. RetryAfter is advisory and must fit the caller's total budget.
type HTTPError = judgmentapi.HTTPError

// EncodeRequest returns the System One JSON body. An empty model omits the
// transport selector for callers budgeting only state and questions.
func EncodeRequest(model string, request judgment.Request) ([]byte, error) {
	return judgmentapi.Marshal(struct {
		Model string `json:"model,omitempty"`
		judgment.Request
	}{model, request})
}

// Evaluate makes one bounded request. Retry and fallback decisions belong to
// the calling workflow, so an optional ranking call cannot stall that workflow.
func (c *Client) Evaluate(ctx context.Context, request judgment.Request) (judgment.Response, error) {
	if len(request.Questions) == 0 {
		return judgment.Response{}, fmt.Errorf("typesafe: at least one question is required")
	}
	for id, question := range request.Questions {
		if id == "" || question.Instructions == nil || (question.Type != judgment.Choice && question.Type != judgment.Noul && question.Type != judgment.Score) {
			return judgment.Response{}, fmt.Errorf("typesafe: invalid question")
		}
	}
	body, err := EncodeRequest(c.Name(), request)
	if err != nil {
		return judgment.Response{}, fmt.Errorf("typesafe: encode request: %w", err)
	}
	raw, err := c.transport.Post(ctx, "/systemone", body)
	if err != nil {
		return judgment.Response{}, err
	}
	return decodeResponse(request, raw)
}

func decodeResponse(request judgment.Request, raw []byte) (judgment.Response, error) {
	// Decoding directly into map[string]float64 turns JSON null into a
	// plausible zero, potentially suppressing the competing option.
	var wire struct {
		judgment.Response
		Answers map[string]struct {
			judgment.Answer
			Probabilities map[string]*float64 `json:"probabilities"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return judgment.Response{}, fmt.Errorf("%w: malformed JSON", judgmentapi.ErrInvalidResponse)
	}
	result := wire.Response
	result.Answers = make(map[string]judgment.Answer, len(wire.Answers))
	for id, a := range wire.Answers {
		if a.Probabilities != nil {
			a.Answer.Probabilities = make(map[string]float64, len(a.Probabilities))
			for option, p := range a.Probabilities {
				if p == nil {
					return result, fmt.Errorf("%w: null probability", judgmentapi.ErrInvalidResponse)
				}
				a.Answer.Probabilities[option] = *p
			}
		}
		result.Answers[id] = a.Answer
	}
	if err := judgmentapi.Validate(request, result); err != nil {
		return result, fmt.Errorf("%w: %w", judgmentapi.ErrInvalidResponse, err)
	}
	return result, nil
}
