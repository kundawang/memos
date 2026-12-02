package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// httpTagCandidateRecorder is the recorded model endpoint for the HTTP-level
// server-candidate-mode test. It captures the tag-input payload on chat
// completions and returns a scripted suggestion.
type httpTagCandidateRecorder struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	payloads []map[string]any
	answer   string
}

func newHTTPTagCandidateRecorder(t *testing.T, answer string) *httpTagCandidateRecorder {
	t.Helper()
	recorder := &httpTagCandidateRecorder{t: t, answer: answer}
	recorder.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case "/v1/chat/completions":
			var chatRequest struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.NewDecoder(req.Body).Decode(&chatRequest))
			require.NotEmpty(t, chatRequest.Messages)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(chatRequest.Messages[len(chatRequest.Messages)-1].Content), &payload))
			recorder.mu.Lock()
			recorder.payloads = append(recorder.payloads, payload)
			answer := recorder.answer
			recorder.mu.Unlock()
			encoded, err := json.Marshal(answer)
			require.NoError(t, err)
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":`+string(encoded)+`}}]}`)
		default:
			t.Errorf("unexpected provider route %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(recorder.server.Close)
	return recorder
}

func (r *httpTagCandidateRecorder) url() string { return r.server.URL }

func (r *httpTagCandidateRecorder) candidateLists() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lists := make([][]string, 0, len(r.payloads))
	for _, payload := range r.payloads {
		raw, ok := payload["candidates"].([]any)
		if !ok {
			lists = append(lists, nil)
			continue
		}
		list := make([]string, 0, len(raw))
		for _, item := range raw {
			if tag, ok := item.(string); ok {
				list = append(list, tag)
			}
		}
		lists = append(lists, list)
	}
	return lists
}

// TestSuggestTagsHTTPServerDerivedCandidates boots the real server and drives
// POST /api/ai:suggestTags over the gRPC-Gateway with the opt-in useMyTags JSON
// field. It proves the generated HTTP wiring sends the server-derived,
// relevance-ranked vocabulary to the model and returns the final tags.
func TestSuggestTagsHTTPServerDerivedCandidates(t *testing.T) {
	ctx := context.Background()
	inst := bootInstance(ctx, t, instanceOptions{instanceURL: "http://127.0.0.1"})
	inst.createAdmin(t)
	token := inst.signIn(t)

	adminName := testAdminUsername
	admin, err := inst.server.Store.GetUser(ctx, &store.FindUser{Username: &adminName})
	require.NoError(t, err)
	require.NotNil(t, admin)

	// The admin's own tagged memos are all inside their read scope. The draft
	// names Kyoto and planning, so the scorer orders the exact-word tags first.
	taggedMemos := []struct {
		uid  string
		tags []string
	}{
		{"http-tag-cand-kyoto", []string{"kyoto"}},
		{"http-tag-cand-planning", []string{"planning"}},
		{"http-tag-cand-hierarchy", []string{"travel/kyoto"}},
	}
	for i := range 5 {
		taggedMemos = append(taggedMemos, struct {
			uid  string
			tags []string
		}{fmt.Sprintf("http-tag-cand-misc-%d", i), []string{"misc"}})
	}
	for _, memo := range taggedMemos {
		_, err := inst.server.Store.CreateMemo(ctx, &store.Memo{
			UID:        memo.uid,
			CreatorID:  admin.ID,
			Content:    "seed " + memo.uid,
			Visibility: store.Private,
			Payload:    &storepb.MemoPayload{Tags: memo.tags},
		})
		require.NoError(t, err)
	}

	recorder := newHTTPTagCandidateRecorder(t, `{"tags":["kyoto"]}`)
	code, body := inst.do(t, http.MethodPatch, "/api/instance/settings/AI", token, map[string]any{
		"aiSetting": map[string]any{
			"providers": []any{map[string]string{
				"id": "p", "type": "OPENAI", "title": "test", "apiKey": "test-key", "endpoint": recorder.url(),
			}},
			"textGeneration": map[string]string{"providerId": "p", "model": "text-model"},
		},
	})
	require.Equal(t, http.StatusOK, code, "%s", body)

	// camelCase is the field name the generated TypeScript client sends.
	code, body = inst.do(t, http.MethodPost, "/api/ai:suggestTags", token, map[string]any{
		"content":   "Planning a Kyoto trip",
		"useMyTags": true,
	})
	require.Equal(t, http.StatusOK, code, "%s", body)
	var response struct {
		Tags []string `json:"tags"`
	}
	require.NoError(t, json.Unmarshal(body, &response))
	require.Equal(t, []string{"kyoto"}, response.Tags)

	lists := recorder.candidateLists()
	require.Len(t, lists, 1, "exactly one model chat request should be recorded")
	require.Equal(t, []string{"kyoto", "planning", "travel/kyoto", "misc"}, lists[0],
		"HTTP path derives and orders the server-side candidates")

	// The same field works in the proto snake_case spelling as well.
	recorder.answer = `{"tags":[]}`
	code, body = inst.do(t, http.MethodPost, "/api/ai:suggestTags", token, map[string]any{
		"content":     "Planning a Kyoto trip",
		"use_my_tags": true,
	})
	require.Equal(t, http.StatusOK, code, "%s", body)
	lists = recorder.candidateLists()
	require.Len(t, lists, 2)
	require.Equal(t, []string{"kyoto", "planning", "travel/kyoto", "misc"}, lists[1])

	// Without the flag the request keeps sending the empty explicit vocabulary.
	code, body = inst.do(t, http.MethodPost, "/api/ai:suggestTags", token, map[string]any{
		"content": "Planning a Kyoto trip",
	})
	require.Equal(t, http.StatusOK, code, "%s", body)
	lists = recorder.candidateLists()
	require.Len(t, lists, 3)
	require.Empty(t, lists[2], "default request keeps the empty explicit candidate behavior")
}
