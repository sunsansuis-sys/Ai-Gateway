//go:build unit

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type realSSEFixture struct {
	Name   string `json:"name"`
	Hash   string `json:"fixture_sha256"`
	Input  int    `json:"input_tokens"`
	Output int    `json:"output_tokens"`
	Cached int    `json:"cached_tokens"`
	Events int    `json:"data_events"`
	Text   string `json:"text"`
}

type realSSEFragmentReader struct {
	reader *bytes.Reader
	limit  int
}

func (r *realSSEFragmentReader) Read(p []byte) (int, error) {
	if len(p) > r.limit {
		p = p[:r.limit]
	}
	return r.reader.Read(p)
}
func realSSEDataLines(body []byte) []string {
	var result []string
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "data:") {
			result = append(result, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return result
}

func TestRealDeepSeekSSEOfflineRegression(t *testing.T) {
	raw, err := os.ReadFile("testdata/sse_real_deepseek/manifest.json")
	require.NoError(t, err)
	var fixtures []realSSEFixture
	require.NoError(t, json.Unmarshal(raw, &fixtures))
	require.Len(t, fixtures, 3)
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			source, err := os.ReadFile("testdata/sse_real_deepseek/" + fixture.Name + ".sse")
			require.NoError(t, err)
			hash := sha256.Sum256(source)
			require.Equal(t, fixture.Hash, hex.EncodeToString(hash[:]))
			expected := realSSEDataLines(source)
			require.Len(t, expected, fixture.Events)
			require.Equal(t, "[DONE]", expected[len(expected)-1])
			// Independently check the golden text and the actual production usage extractor.
			var text strings.Builder
			var usage *OpenAIUsage
			for _, payload := range expected {
				if payload == "[DONE]" {
					continue
				}
				var event struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				require.NoError(t, json.Unmarshal([]byte(payload), &event))
				for _, choice := range event.Choices {
					text.WriteString(choice.Delta.Content)
				}
				if u := extractCCStreamUsage(payload); u != nil {
					usage = u
				}
			}
			require.Equal(t, fixture.Text, text.String())
			require.NotNil(t, usage)
			require.Equal(t, fixture.Input, usage.InputTokens)
			require.Equal(t, fixture.Output, usage.OutputTokens)
			require.Equal(t, fixture.Cached, usage.CacheReadInputTokens)
			for _, crlf := range []bool{false, true} {
				for _, size := range []int{1, 7, 4096} {
					t.Run(fmt.Sprintf("crlf=%v/read=%d", crlf, size), func(t *testing.T) {
						input := source
						if crlf {
							input = bytes.ReplaceAll(source, []byte("\n"), []byte("\r\n"))
						}
						body := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"offline fixture replay"}],"stream":true,"stream_options":{"include_usage":true}}`)
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
						upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(&realSSEFragmentReader{bytes.NewReader(input), size})}}
						svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
						account := rawChatCompletionsTestAccount()
						account.Platform = "deepseek"
						result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
						require.NoError(t, err)
						require.NotNil(t, result)
						require.Equal(t, fixture.Input, result.Usage.InputTokens)
						require.Equal(t, fixture.Output, result.Usage.OutputTokens)
						require.Equal(t, fixture.Cached, result.Usage.CacheReadInputTokens)
						require.Equal(t, expected, realSSEDataLines(recorder.Body.Bytes()), "event order/content and usage must survive fragment boundaries")
					})
				}
			}
		})
	}
}
