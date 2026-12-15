package service

import "github.com/tidwall/gjson"

type openAIReasoningValidationFields struct {
	model, reasoningEffort, flatEffort, outputEffort gjson.Result
}

// Borrowed views are consumed synchronously before any body mutation. Preserve
// gjson's first matching path semantics, including duplicate parent keys whose
// first value has no effort child. Never cache these views across body rewrites.
func scanOpenAIReasoningValidation(body []byte, rejectReasoning func(gjson.Result) bool) (f openAIReasoningValidationFields) {
	parseRawJSONView(body).ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "model":
			if !f.model.Exists() {
				f.model = value
			}
		case "reasoning":
			if !f.reasoningEffort.Exists() {
				f.reasoningEffort = value.Get("effort")
				// The primary effort has the highest validation precedence. Preserve
				// early rejection without walking a large trailing messages payload.
				if f.reasoningEffort.Exists() && rejectReasoning != nil && rejectReasoning(f.reasoningEffort) {
					return false
				}
			}
		case "reasoning_effort":
			if !f.flatEffort.Exists() {
				f.flatEffort = value
			}
		case "output_config":
			if !f.outputEffort.Exists() {
				f.outputEffort = value.Get("effort")
			}
		}
		return !(f.model.Exists() && f.reasoningEffort.Exists() && f.flatEffort.Exists() && f.outputEffort.Exists())
	})
	return
}
