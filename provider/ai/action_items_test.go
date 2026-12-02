package ai

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// recordedChatServer serves one scripted chat-completion reply and counts
// requests. It is the "recorded model response" harness for the AI contract:
// each preview must produce exactly one generation request.
func recordedChatServer(t *testing.T, replyContent string, status int) (*httptest.Server, *atomic.Int32, *[]map[string]any) {
	t.Helper()
	var requests []map[string]any
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		require.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-recorded","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":`))
		encoded, _ := json.Marshal(replyContent)
		_, _ = w.Write(encoded)
		_, _ = w.Write([]byte(`}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`))
	}))
	t.Cleanup(server.Close)
	return server, &count, &requests
}

func actionItemsProvider(server *httptest.Server) ProviderConfig {
	return ProviderConfig{
		ID:       "recorded-openai",
		Type:     ProviderOpenAI,
		Endpoint: server.URL + "/v1",
		APIKey:   "sk-test",
	}
}

func TestExtractActionItemsParsesRecordedCandidates(t *testing.T) {
	reply := `{"items":[{"text":"周三先备份","source":"周三上午先完成数据库备份"},{"text":"备份后通知用户","source":"备份完成后再通知全体用户"}]}`
	server, count, requests := recordedChatServer(t, reply, http.StatusOK)

	drafts, err := ExtractActionItems(context.Background(), actionItemsProvider(server), "gpt-test", "周三上午先完成数据库备份，备份完成后再通知全体用户。")
	require.NoError(t, err)
	require.Equal(t, []ActionItemDraft{
		{Text: "周三先备份", SourceSnippet: "周三上午先完成数据库备份"},
		{Text: "备份后通知用户", SourceSnippet: "备份完成后再通知全体用户"},
	}, drafts)
	require.Equal(t, int32(1), count.Load(), "one provider call per extraction")
	require.Len(t, *requests, 1)

	body := (*requests)[0]
	require.Equal(t, "gpt-test", body["model"])
	// The bounded memo body reaches the model as data in the user message.
	messages, ok := body["messages"].([]any)
	require.True(t, ok)
	require.Len(t, messages, 2)
	userMessage, ok := messages[1].(map[string]any)
	require.True(t, ok)
	input, ok := userMessage["content"].(string)
	require.True(t, ok)
	require.Contains(t, input, "周三上午先完成数据库备份")
	require.Contains(t, input, "memo_content")
	// A named OpenAI-type provider gets the JSON object response mode.
	require.NotNil(t, body["response_format"])
}

func TestExtractActionItemsAcceptsFencedJSON(t *testing.T) {
	reply := "Here are the items:\n```json\n{\"items\":[{\"text\":\"fix login redirect\",\"source\":\"fix the login redirect\"}]}\n```"
	server, count, _ := recordedChatServer(t, reply, http.StatusOK)

	drafts, err := ExtractActionItems(context.Background(), actionItemsProvider(server), "gpt-test", "fix the login redirect")
	require.NoError(t, err)
	require.Len(t, drafts, 1)
	require.Equal(t, "fix login redirect", drafts[0].Text)
	require.Equal(t, int32(1), count.Load())
}

func TestExtractActionItemsBadJSONIsDiagnosticAndNotRetried(t *testing.T) {
	for name, reply := range map[string]string{
		"plain prose":     "I cannot extract action items from this note.",
		"broken object":   `{"items": [`,
		"wrong item type": `{"items":"not-an-array"}`,
		"missing items":   `{"candidates":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, count, _ := recordedChatServer(t, reply, http.StatusOK)

			_, err := ExtractActionItems(context.Background(), actionItemsProvider(server), "gpt-test", "meeting notes")
			var parseErr *ActionItemsParseError
			require.ErrorAs(t, err, &parseErr)
			require.NotEmpty(t, parseErr.RawExcerpt, "the diagnostic carries a bounded raw excerpt")
			require.Equal(t, int32(1), count.Load(), "a bad reply must not trigger a second billed call")
		})
	}
}

func TestExtractActionItemsPropagatesProviderFailure(t *testing.T) {
	server, count, _ := recordedChatServer(t, `{"error":{"message":"boom","type":"server_error"}}`, http.StatusInternalServerError)

	// Single attempt keeps the SDK's own 5xx retries out of the count assertion;
	// the feature itself never retries a parsed-but-invalid reply either.
	ctx := WithSingleAttempt(context.Background())
	_, err := ExtractActionItems(ctx, actionItemsProvider(server), "gpt-test", "notes")
	require.Error(t, err)
	var parseErr *ActionItemsParseError
	require.False(t, stderrors.As(err, &parseErr), "a 5xx provider failure is not a parse error")
	require.Equal(t, int32(1), count.Load())
}
