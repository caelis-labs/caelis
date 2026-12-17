// Package judgmentapi owns the bounded HTTP transport and validation shared
// by System One and Decisions evaluators.
package judgmentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
)

const maxBodyBytes = 2 << 20

// Config fixes endpoint, credentials, and model for one client. Timeout bounds
// the complete call; the caller's earlier deadline always takes precedence.
type Config struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
	Timeout    time.Duration
}

// Client evaluates requests without retaining their evidence or answers.
type Client struct{ config Config }

// New validates configuration without making a network request.
func New(config Config) (*Client, error) {
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if config.BaseURL == "" {
		return nil, fmt.Errorf("judgment: missing API endpoint")
	}
	endpoint, err := url.Parse(config.BaseURL)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") {
		return nil, fmt.Errorf("judgment: invalid API endpoint")
	}
	config.APIKey = strings.TrimSpace(config.APIKey)
	if config.APIKey == "" {
		return nil, fmt.Errorf("judgment: API key is required")
	}
	config.Model = strings.TrimSpace(config.Model)
	if config.Model == "" {
		return nil, fmt.Errorf("judgment: missing model")
	}
	if config.Timeout <= 0 {
		config.Timeout = 10 * time.Second
	}
	if config.HTTPClient == nil {
		config.HTTPClient = &http.Client{}
	}
	// Never forward a credential or request evidence to a redirected endpoint.
	httpClient := *config.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	config.HTTPClient = &httpClient
	return &Client{config: config}, nil
}

// Name returns the configured upstream model ID.
func (c *Client) Name() string { return c.config.Model }

// HTTPError reports a service failure without exposing provider bodies or
// credentials. RetryAfter is advisory and must fit the caller's total budget.
type HTTPError struct {
	StatusCode int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("judgment: HTTP %d", e.StatusCode) }

// Marshal encodes a compact application/json payload without HTML escaping.
func Marshal(v any) ([]byte, error) {
	var dst bytes.Buffer
	enc := json.NewEncoder(&dst)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(dst.Bytes(), []byte("\n")), nil
}

// ErrInvalidResponse marks an unusable successful HTTP response.
var ErrInvalidResponse = errors.New("judgment: invalid response")

// Post sends one request without redirecting or retrying.
func (c *Client) Post(ctx context.Context, path string, body []byte) ([]byte, error) {
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("judgment: request exceeds byte budget")
	}
	ctx, cancel := context.WithTimeout(ctx, c.config.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.config.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.config.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		return nil, fmt.Errorf("judgment: transport unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		retry, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return nil, &HTTPError{StatusCode: response.StatusCode, RetryAfter: time.Duration(max(0, min(retry, 3600))) * time.Second}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("judgment: response unavailable")
	}
	if len(raw) > maxBodyBytes {
		return nil, fmt.Errorf("%w: oversized body", ErrInvalidResponse)
	}
	return raw, nil
}

func probability(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}

// Validate checks the entire response against the original typed questions.
func Validate(request judgment.Request, result judgment.Response) error {
	if strings.TrimSpace(result.Model) == "" || len(result.Answers) != len(request.Questions) || result.Usage.InputTokens < 0 || result.Usage.OutputTokens < 0 {
		return fmt.Errorf("judgment: incomplete response")
	}
	for id, question := range request.Questions {
		answer, ok := result.Answers[id]
		if !ok || answer.Type != question.Type {
			return fmt.Errorf("judgment: missing or mismatched answer")
		}
		if answer.Type == judgment.Noul {
			if answer.Noul == nil || !probability(*answer.Noul) {
				return fmt.Errorf("judgment: invalid yes/no probability")
			}
			continue
		}
		if answer.Confidence == nil || !probability(*answer.Confidence) || len(answer.Probabilities) == 0 {
			return fmt.Errorf("judgment: missing answer distribution")
		}
		total := 0.0
		for _, p := range answer.Probabilities {
			if !probability(p) {
				return fmt.Errorf("judgment: invalid answer probability")
			}
			total += p
		}
		if math.Abs(total-1) > 0.01+1e-9 {
			return fmt.Errorf("judgment: invalid probability sum")
		}
		criteria, err := json.Marshal(question.Criteria)
		if err != nil {
			return fmt.Errorf("judgment: invalid criteria")
		}
		if answer.Type == judgment.Choice {
			var options map[string]json.RawMessage
			if json.Unmarshal(criteria, &options) != nil || len(options) != len(answer.Probabilities) {
				return fmt.Errorf("judgment: choice distribution does not match options")
			}
			if _, exists := options[answer.Choice]; !exists {
				return fmt.Errorf("judgment: unknown choice")
			}
			for option := range answer.Probabilities {
				if _, exists := options[option]; !exists {
					return fmt.Errorf("judgment: unknown choice probability")
				}
				if answer.Probabilities[option] > answer.Probabilities[answer.Choice] {
					return fmt.Errorf("judgment: choice contradicts its distribution")
				}
			}
		} else {
			var levels []json.RawMessage
			if json.Unmarshal(criteria, &levels) != nil || len(levels) < 2 || len(levels) != len(answer.Probabilities) || answer.Score == nil || *answer.Score < 0 || *answer.Score > float64(len(levels)-1) {
				return fmt.Errorf("judgment: invalid score")
			}
			for index := range levels {
				if _, exists := answer.Probabilities[strconv.Itoa(index)]; !exists {
					return fmt.Errorf("judgment: unknown score level")
				}
			}
		}
	}
	return nil
}
