package service

// Frozen pre-change validator used only by equivalence tests and benchmarks.
import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"strings"
)

func legacyValidateGPT61RawEffort(body []byte, model string) error {
	if !openai.IsGPT61SolModelSpelling(model) && !openai.IsGPT61TerraModelSpelling(model) && openai.GPT62ModelID(model) == "" {
		return nil
	}
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "output_config.effort"} {
		if err := openai.ValidateGPT61ReasoningEffort(model, gjson.GetBytes(body, path).String()); err != nil {
			return err
		}
	}
	requestedModel := openai.CanonicalizeOpenAIModelAliasSpelling(gjson.GetBytes(body, "model").String())
	for _, effort := range []string{"none", "minimal"} {
		if strings.HasSuffix(strings.ToLower(requestedModel), "-"+effort) {
			return openai.ValidateGPT61ReasoningEffort(model, effort)
		}
	}
	return nil
}
