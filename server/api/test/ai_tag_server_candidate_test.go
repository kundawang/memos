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

	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// tagCandidateModelInput is the {draft, candidates} payload SuggestTags sends
// to the text model, decoded from the provider chat message.
type tagCandidateModelInput struct {
	Draft      string   `json:"draft"`
	Candidates []string `json:"candidates"`
}

// tagCandidateModelRecorder is a recorded OpenAI-compatible model endpoint. It
// records every tag-input payload it receives and answers each request with the
// next scripted assistant content string, so a test can assert both candidate
// visibility/order and the final tags the service returns.
type tagCandidateModelRecorder struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	inputs  []tagCandidateModelInput
	replies []string
}

func newTagCandidateModelRecorder(t *testing.T, replies ...string) *tagCandidateModelRecorder {
	t.Helper()
	recorder := &tagCandidateModelRecorder{t: t, replies: replies}
	recorder.server = httptest.NewServer(http.HandlerFunc(recorder.handle))
	t.Cleanup(recorder.server.Close)
	return recorder
}

func (r *tagCandidateModelRecorder) handle(w http.ResponseWriter, request *http.Request) {
	var chatRequest struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(request.Body).Decode(&chatRequest); err != nil {
		r.t.Errorf("decode model request: %v", err)
		return
	}
	if len(chatRequest.Messages) == 0 {
		r.t.Errorf("model request carried no messages")
		return
	}
	var input tagCandidateModelInput
	if err := json.Unmarshal([]byte(chatRequest.Messages[len(chatRequest.Messages)-1].Content), &input); err != nil {
		r.t.Errorf("decode tag suggestion input: %v", err)
		return
	}

	r.mu.Lock()
	r.inputs = append(r.inputs, input)
	answer := ""
	if len(r.replies) > 0 {
		answer = r.replies[0]
		r.replies = r.replies[1:]
	}
	r.mu.Unlock()

	// The assistant content is a JSON string inside the chat completion
	// envelope; json.Marshal turns the scripted JSON object text into that
	// string literal.
	encodedAnswer, err := json.Marshal(answer)
	require.NoError(r.t, err)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, fmt.Sprintf(
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%s}}]}`,
		encodedAnswer,
	))
}

func (r *tagCandidateModelRecorder) URL() string {
	return r.server.URL
}

func (r *tagCandidateModelRecorder) recordedInputs() []tagCandidateModelInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tagCandidateModelInput(nil), r.inputs...)
}

// configureTagCandidateAI points the instance AI text-generation setting at the
// recording model endpoint.
func configureTagCandidateAI(t *testing.T, ts *TestService, endpoint string) {
	t.Helper()
	_, err := ts.Store.UpsertInstanceSetting(context.Background(), &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_AI,
		Value: &storepb.InstanceSetting_AiSetting{AiSetting: &storepb.InstanceAISetting{
			Providers: []*storepb.AIProviderConfig{{
				Id:       "tag-candidate-model",
				Title:    "Recording Tag Model",
				Type:     storepb.AIProviderType_OPENAI,
				Endpoint: endpoint,
				ApiKey:   "test-key",
			}},
			TextGeneration: &storepb.TextGenerationConfig{ProviderId: "tag-candidate-model", Model: "tag-model"},
		}},
	})
	require.NoError(t, err)
}

// TestSuggestTagsServerDerivedCandidates verifies the opt-in server candidate
// mode end to end with two users and mixed placements. The reader sees tags
// from public, protected, their own private and the joined Space memos, but
// never the other user's private memo or a Space they have not joined. The
// recorded model input proves relevance ordering; the scripted replies prove
// deduplication, filtering of out-of-vocabulary model tags, and survival of a
// reasonable new tag. The explicit candidate_tags path keeps legacy precedence
// and the flag is opt-in.
func TestSuggestTagsServerDerivedCandidates(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	reader, err := ts.CreateRegularUser(ctx, "tag-cand-reader")
	require.NoError(t, err)
	owner, err := ts.CreateRegularUser(ctx, "tag-cand-owner")
	require.NoError(t, err)
	readerCtx := ts.CreateUserContext(ctx, reader.ID)

	// One shared Space the reader actively joins through the invitation flow,
	// and one owner-only Space the reader has no membership in.
	sharedSpace, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "tag-cand-shared-space", Title: "Shared Space"}, owner.ID)
	require.NoError(t, err)
	_, err = ts.InviteAndAcceptSpaceMember(ctx, &store.SpaceMember{
		SpaceID: sharedSpace.ID,
		UserID:  reader.ID,
		Role:    store.SpaceMemberRoleUser,
	}, owner.ID)
	require.NoError(t, err)
	ownerSpace, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "tag-cand-owner-space", Title: "Owner Only Space"}, owner.ID)
	require.NoError(t, err)

	createFixtureMemo := func(memo *store.Memo) {
		t.Helper()
		_, err := ts.Store.CreateMemo(ctx, memo)
		require.NoError(t, err)
	}

	createFixtureMemo(&store.Memo{
		UID: "tag-cand-public-travel", CreatorID: owner.ID, Content: "public travel notes", Visibility: store.Public,
		Payload: &storepb.MemoPayload{Tags: []string{"travel"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "tag-cand-protected-world", CreatorID: owner.ID, Content: "protected notes", Visibility: store.Protected,
		Payload: &storepb.MemoPayload{Tags: []string{"world-culture"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "tag-cand-shared-kyoto", CreatorID: owner.ID, Content: "kyoto planning", Visibility: store.SpaceAudience,
		SpaceID: &sharedSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"travel/kyoto", "planning"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "tag-cand-reader-private", CreatorID: reader.ID, Content: "reader private notes", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"my-reading"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "tag-cand-owner-private", CreatorID: owner.ID, Content: "secret project", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"secret-project"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "tag-cand-owner-space-memo", CreatorID: owner.ID, Content: "owner-only space notes", Visibility: store.SpaceAudience,
		SpaceID: &ownerSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"other-space-secret"}},
	})

	// Four scripted replies, one per SuggestTags call below.
	recorder := newTagCandidateModelRecorder(t,
		`{"tags":["planning","planning","travel/kyoto","secret-project","my-reading"]}`,
		`{"tags":[],"newTag":"kyoto-food"}`,
		`{"tags":["planning"]}`,
		`{"tags":["travel","planning","travel"]}`,
	)
	configureTagCandidateAI(t, ts, recorder.URL())

	// 1. Opt-in server mode: candidates are visibility-correct and relevance
	// ordered for the draft "Planning a trip to Kyoto in spring".
	resp, err := ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content:   "Planning a trip to Kyoto in spring",
		UseMyTags: true,
	})
	require.NoError(t, err)
	inputs := recorder.recordedInputs()
	require.Len(t, inputs, 1)
	require.Equal(t, "Planning a trip to Kyoto in spring", inputs[0].Draft)
	require.Equal(t, []string{
		"planning",     // the draft names it directly: strongest relevance
		"travel/kyoto", // its kyoto segment appears in the draft
		"my-reading",   // zero relevance tie; alphabetical before travel/world
		"travel",
		"world-culture", // a PROTECTED memo of another user is readable
	}, inputs[0].Candidates, "only readable tags reach the model, relevance first then spelling")
	require.NotContains(t, inputs[0].Candidates, "secret-project", "another user's private memo must not leak")
	require.NotContains(t, inputs[0].Candidates, "other-space-secret", "a Space the reader has not joined must not leak")
	require.Contains(t, inputs[0].Candidates, "my-reading", "the reader's own private memo is readable")
	require.Equal(t, []string{"planning", "travel/kyoto", "my-reading"}, resp.Tags,
		"duplicates collapse and model tags outside the candidate vocabulary are filtered")

	// 2. No existing candidate fits: the model may still return one reasonable
	// new tag, which survives grammar and draft checks.
	resp, err = ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content:   "A guide to Kyoto food markets",
		UseMyTags: true,
	})
	require.NoError(t, err)
	inputs = recorder.recordedInputs()
	require.Len(t, inputs, 2)
	require.NotEmpty(t, inputs[1].Candidates, "server mode still supplies the readable vocabulary")
	require.Equal(t, []string{"kyoto-food"}, resp.Tags, "a reasonable new tag is allowed")

	// 3. Without the flag the request keeps the old behavior: an empty
	// vocabulary is sent and a model tag that is not a candidate is not adopted.
	resp, err = ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content: "Planning a trip",
	})
	require.NoError(t, err)
	inputs = recorder.recordedInputs()
	require.Len(t, inputs, 3)
	require.Empty(t, inputs[2].Candidates, "server candidate mode is opt-in")
	require.Empty(t, resp.Tags, "with no candidates the model's tags array yields no suggestions")

	// 4. An explicit candidate_tags list keeps its legacy behavior and wins over
	// the flag: invalid values are dropped, duplicates removed, and the server
	// corpus is not collected.
	resp, err = ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content:       "Planning a trip",
		CandidateTags: []string{"travel", "not a tag", "planning", "travel"},
		UseMyTags:     true,
	})
	require.NoError(t, err)
	inputs = recorder.recordedInputs()
	require.Len(t, inputs, 4)
	require.Equal(t, []string{"travel", "planning"}, inputs[3].Candidates,
		"explicit candidates are validated and deduplicated in request order")
	require.Equal(t, []string{"travel", "planning"}, resp.Tags, "duplicate model echoes collapse")
}

// TestSuggestTagsServerDerivedCandidatesRequiresAuth ensures the new mode is
// behind the same authenticated endpoint as the rest of SuggestTags and that an
// unauthenticated call never reaches the model.
func TestSuggestTagsServerDerivedCandidatesRequiresAuth(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()

	recorder := newTagCandidateModelRecorder(t, `{"tags":["anything"]}`)
	configureTagCandidateAI(t, ts, recorder.URL())

	_, err := ts.Service.SuggestTags(context.Background(), &apipb.SuggestTagsRequest{
		Content:   "Planning a trip",
		UseMyTags: true,
	})
	require.Error(t, err)
	require.Empty(t, recorder.recordedInputs(), "the unauthenticated call must never reach the model")
}
