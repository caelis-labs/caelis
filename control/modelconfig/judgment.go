package modelconfig

import (
	"fmt"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig/internal/judgmentapi"
	"github.com/caelis-labs/caelis/control/modelconfig/typesafe"
)

// APISystemOne identifies the typed evaluation protocol. It is configuration
// vocabulary only; conversational model factories do not implement it.
const APISystemOne model.APIType = "typesafe-system-one"

// APIOpenAIDecisions selects the typed Decisions endpoint independently of Responses.
const APIOpenAIDecisions model.APIType = "openai-decisions"

func judgmentDefaults() ModelDefaults {
	return ModelDefaults{ContextWindowTokens: 32000, MaxOutputTokens: 4096, ReasoningMode: modelcatalog.ReasoningModeNone, ImageInput: boolPointer(false), AudioInput: boolPointer(false)}
}

func judgmentAPI(api model.APIType) bool { return api == APISystemOne || api == APIOpenAIDecisions }

// JudgmentHTTPError reports a failed typed request without a response body.
type JudgmentHTTPError = judgmentapi.HTTPError

// ErrInvalidJudgment identifies an unusable successful response from either protocol.
var ErrInvalidJudgment = judgmentapi.ErrInvalidResponse

// IsJudgment reports whether configuration selects a typed evaluator.
func IsJudgment(config Config) bool { return judgmentAPI(NormalizeConfig(config).API) }

// BuildJudgment constructs a typed evaluator from resolved Host credentials.
func BuildJudgment(config Config) (judgment.Evaluator, error) {
	config = NormalizeConfig(config)
	if !judgmentAPI(config.API) {
		return nil, fmt.Errorf("modelconfig: model does not support typed judgments")
	}
	if config.Provider == "magpie" && config.AuthType == model.AuthNone && config.Token == "" {
		config.Token = "magpie"
	}
	cfg := judgmentapi.Config{
		BaseURL: config.BaseURL, APIKey: config.Token, Model: config.Model,
		HTTPClient: config.HTTPClient, Timeout: min(config.Timeout, 10*time.Second),
	}
	if config.API == APIOpenAIDecisions {
		client, err := judgmentapi.New(cfg)
		if err != nil {
			return nil, err
		}
		return decisionsEvaluator{client}, nil
	}
	return typesafe.New(cfg)
}
