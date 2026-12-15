package service

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

var sseUsageScanCases = []string{
	`{"type":"custom","message":{},"message":{"usage":{"cached_tokens":5}}}`,
	`{"type":"message_start","message":null,"message":{"usage":{"input_tokens":8}}}`,
	`{"type":"custom","usage":null,"usage":{"cached_tokens":5}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"你好 \n"}}`,
	`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"usage\":1}"}}`,
	`{"type":"message_start","message":{"usage":{"input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":3},"cache_read_input_tokens":5}}}`,
	`{"type":"message_delta","usage":{"input_tokens":12,"output_tokens":10,"prompt_tokens":20,"prompt_cache_hit_tokens":8}}`,
	`{"type":"custom","message":{"usage":{"cached_tokens":9}},"usage":null}`,
	`{"type":"message_delta","type":"message_start","usage":{"output_tokens":2},"usage":{"output_tokens":9}}`,
	`{"type":"message_stop"}`, `{"type":"error","error":{"message":"broken"}}`, `[DONE]`, ``,
	`{"type":"message_delta","us\u0061ge":{"output_tokens":7}}`,
	`{"type":"message_delta","usage":{"output_tokens":4}`, `null`, `[]`,
}

func TestSSEUsageScanParity(t *testing.T) {
	for i, data := range sseUsageScanCases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			old, new := ClaudeUsage{InputTokens: 17, OutputTokens: 3, CacheReadInputTokens: 2}, ClaudeUsage{InputTokens: 17, OutputTokens: 3, CacheReadInputTokens: 2}
			baselineSSEUsagePassthrough(data, &old)
			parseSSEUsagePassthrough(data, &new)
			require.Equal(t, old, new)
		})
	}
}
func FuzzSSEUsageScanParity(f *testing.F) {
	for _, data := range sseUsageScanCases {
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data string) {
		old, new := ClaudeUsage{InputTokens: 17, OutputTokens: 3}, ClaudeUsage{InputTokens: 17, OutputTokens: 3}
		baselineSSEUsagePassthrough(data, &old)
		parseSSEUsagePassthrough(data, &new)
		require.Equal(t, old, new)
	})
}

var sseScanSink ClaudeUsage

func BenchmarkSSEUsageScan(b *testing.B) {
	for _, size := range []int{128, 4096, 65536} {
		data := `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + strings.Repeat("x", size) + `"}}`
		for _, variant := range []struct {
			name string
			fn   func(string, *ClaudeUsage)
		}{{"baseline", baselineSSEUsagePassthrough}, {"optimized", parseSSEUsagePassthrough}} {
			b.Run(fmt.Sprintf("delta_%d/%s", size, variant.name), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					variant.fn(data, &sseScanSink)
				}
			})
		}
	}
	for _, variant := range []struct {
		name string
		fn   func(string, *ClaudeUsage)
	}{{"baseline", baselineSSEUsagePassthrough}, {"optimized", parseSSEUsagePassthrough}} {
		b.Run("usage/"+variant.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				variant.fn(sseUsageScanCases[2], &sseScanSink)
			}
		})
	}
}
