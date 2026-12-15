package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIReasoningScanEquivalent(t *testing.T) {
	bodies := []string{
		`{}`, `{"model":"gpt-6.1-sol-none"}`, `{"reasoning":{"effort":"none"},"reasoning_effort":"high"}`,
		`{"reasoning":null,"reasoning":{"effort":"low"},"output_config":{"effort":"max"}}`,
		`{"reasoning":"text","reasoning":{"effort":"none"}}`,
		`{"reasoning":{"effort":null},"reasoning":{"effort":"none"}}`,
		`{"reasoning":{"effort":"high","effort":"none"},"model":"gpt-6.1-terra"}`,
		`{"reasoning_effort":null,"reasoning_effort":"none","model":null,"model":"gpt-6.1-sol-none"}`,
		`{"rea\u0073oning":{"eff\u006frt":"none"},"output_config":{"effort":false}}`,
		`{"reasoning":[{"effort":"none"}],"reasoning":{"effort":"minimal"}}`,
		`{"messages":[{"content":"reasoning effort is not a root field"}],"model":"gpt-6.1-sol"}`,
	}
	for _, body := range bodies {
		checkReasoningScan(t, []byte(body))
	}
}
func checkReasoningScan(t *testing.T, body []byte) {
	t.Helper()
	original := string(body)
	f := scanOpenAIReasoningValidation(body, nil)
	for path, got := range map[string]gjson.Result{"model": f.model, "reasoning.effort": f.reasoningEffort, "reasoning_effort": f.flatEffort, "output_config.effort": f.outputEffort} {
		want := gjson.GetBytes(body, path)
		require.Equal(t, want.Exists(), got.Exists(), "%s %s", path, body)
		require.Equal(t, want.Type, got.Type, "%s %s", path, body)
		require.Equal(t, want.Raw, got.Raw, "%s %s", path, body)
		require.Equal(t, want.String(), got.String(), "%s %s", path, body)
	}
	for _, model := range []string{"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6-sol"} {
		require.Equal(t, fmt.Sprint(legacyValidateGPT61RawEffort(body, model)), fmt.Sprint(validateGPT61RawEffort(body, model)))
	}
	require.Equal(t, original, string(body))
}
func FuzzOpenAIReasoningScanEquivalent(f *testing.F) {
	for _, body := range []string{`{}`, `{"reasoning":null,"reasoning":{"effort":"none"}}`, `{"model":"gpt-6.1-sol","messages":[]}`} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if !json.Valid(body) || !gjson.ParseBytes(body).IsObject() {
			t.Skip()
		}
		checkReasoningScan(t, body)
	})
}

var reasoningScanBenchmarkErr error

func BenchmarkOpenAIReasoningValidation(b *testing.B) {
	for _, size := range []int{1024, 64 * 1024, 1024 * 1024} {
		for _, position := range []string{"head", "tail"} {
			metadata := `"model":"gpt-6.1-sol","reasoning":{"effort":"high"}`
			payload := `"messages":[{"role":"user","content":"` + strings.Repeat("x", size) + `"}]`
			body := []byte("{" + metadata + "," + payload + "}")
			if position == "tail" {
				body = []byte("{" + payload + "," + metadata + "}")
			}
			for _, impl := range []struct {
				name string
				fn   func([]byte, string) error
			}{{"Legacy", legacyValidateGPT61RawEffort}, {"RootWalk", validateGPT61RawEffort}} {
				b.Run(fmt.Sprintf("%d/%s/%s", size, position, impl.name), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(body)))
					for i := 0; i < b.N; i++ {
						reasoningScanBenchmarkErr = impl.fn(body, "gpt-6.1-sol")
					}
				})
			}
		}
	}
}

func BenchmarkOpenAIReasoningEarlyRejection(b *testing.B) {
	body := []byte(`{"reasoning":{"effort":"none"},"messages":[{"content":"` + strings.Repeat("x", 1024*1024) + `"}]}`)
	for _, impl := range []struct {
		name string
		fn   func([]byte, string) error
	}{{"Legacy", legacyValidateGPT61RawEffort}, {"RootWalk", validateGPT61RawEffort}} {
		b.Run(impl.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				reasoningScanBenchmarkErr = impl.fn(body, "gpt-6.1-sol")
			}
		})
	}
}
