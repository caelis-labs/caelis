package modelconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/control/modelconfig/internal/judgmentapi"
)

// Decisions only needs the two primitives used for Guardian screening.
type decisionsEvaluator struct{ transport *judgmentapi.Client }

func (e decisionsEvaluator) Name() string         { return e.transport.Name() }
func (e decisionsEvaluator) ProviderName() string { return "openai" }

type decisionChoice struct {
	Value       string `json:"value"`
	Description string `json:"description"`
}
type decisionQuestion struct {
	Name         string           `json:"name"`
	Type         string           `json:"type"`
	Instructions string           `json:"instructions"`
	Choices      []decisionChoice `json:"choices,omitempty"`
}

func encodeDecisions(model string, r judgment.Request) ([]byte, error) {
	if len(r.Questions) == 0 {
		return nil, fmt.Errorf("decisions: missing questions")
	}
	questions := make([]decisionQuestion, 0, len(r.Questions))
	for _, name := range slices.Sorted(maps.Keys(r.Questions)) {
		q := r.Questions[name]
		instructions, ok := q.Instructions.(string)
		if !ok || name == "" || instructions == "" {
			return nil, fmt.Errorf("decisions: invalid question")
		}
		item := decisionQuestion{Name: name, Instructions: instructions}
		criteria, err := judgmentapi.Marshal(q.Criteria)
		if err != nil {
			return nil, err
		}
		switch q.Type {
		case judgment.Choice:
			item.Type = "choice"
			var options map[string]json.RawMessage
			if json.Unmarshal(criteria, &options) != nil || len(options) < 2 || len(options) > 255 {
				return nil, fmt.Errorf("decisions: invalid choices")
			}
			for _, id := range slices.Sorted(maps.Keys(options)) {
				description := string(options[id])
				if len(description) > 0 && description[0] == '"' {
					if err := json.Unmarshal(options[id], &description); err != nil {
						return nil, err
					}
				}
				item.Choices = append(item.Choices, decisionChoice{Value: id, Description: description})
			}
		case judgment.Noul:
			item.Type = "predicate"
			// Predicates have no separate criteria field. Keep both definitions
			// with their question so the evidence gates see the same instructions.
			if q.Criteria != nil {
				item.Instructions += "\nCriteria: " + string(criteria)
			}
		default:
			return nil, fmt.Errorf("decisions: unsupported question type")
		}
		questions = append(questions, item)
	}
	input := []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_json", "data": r.State}}}}
	return judgmentapi.Marshal(map[string]any{"model": model, "input": input, "questions": questions})
}

func (e decisionsEvaluator) Evaluate(ctx context.Context, r judgment.Request) (judgment.Response, error) {
	body, err := encodeDecisions(e.Name(), r)
	if err != nil {
		return judgment.Response{}, err
	}
	raw, err := e.transport.Post(ctx, "/decisions", body)
	if err != nil {
		return judgment.Response{}, err
	}
	return decodeDecisions(r, raw)
}

func decodeDecisions(r judgment.Request, raw []byte) (judgment.Response, error) {
	var wire struct {
		Model   string         `json:"model"`
		Usage   judgment.Usage `json:"usage"`
		Answers []struct {
			Name          string   `json:"name"`
			Type          string   `json:"type"`
			Choice        *string  `json:"choice"`
			Confidence    *float64 `json:"confidence"`
			Probability   *float64 `json:"probability"`
			Probabilities []struct {
				Value       *string  `json:"value"`
				Probability *float64 `json:"probability"`
			} `json:"probabilities"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return judgment.Response{}, judgmentapi.ErrInvalidResponse
	}
	out := judgment.Response{Model: wire.Model, Usage: wire.Usage, Answers: make(map[string]judgment.Answer)}
	for _, a := range wire.Answers {
		if _, dup := out.Answers[a.Name]; dup || a.Name == "" {
			return out, judgmentapi.ErrInvalidResponse
		}
		switch a.Type {
		case "predicate":
			out.Answers[a.Name] = judgment.Answer{Type: judgment.Noul, Noul: a.Probability}
		case "choice":
			if a.Choice == nil {
				return out, judgmentapi.ErrInvalidResponse
			}
			dist := make(map[string]float64, len(a.Probabilities))
			for _, p := range a.Probabilities {
				if p.Value == nil || p.Probability == nil {
					return out, judgmentapi.ErrInvalidResponse
				}
				if _, dup := dist[*p.Value]; dup {
					return out, judgmentapi.ErrInvalidResponse
				}
				dist[*p.Value] = *p.Probability
			}
			out.Answers[a.Name] = judgment.Answer{Type: judgment.Choice, Choice: *a.Choice, Probabilities: dist, Confidence: a.Confidence}
		default:
			return out, judgmentapi.ErrInvalidResponse
		}
	}
	if err := judgmentapi.Validate(r, out); err != nil {
		return out, fmt.Errorf("%w: %w", judgmentapi.ErrInvalidResponse, err)
	}
	return out, nil
}
