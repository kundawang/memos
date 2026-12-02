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

// candidateModeInput is the {draft, candidates} payload SuggestTags sends to the
// text model, decoded from the provider chat message.
type candidateModeInput struct {
	Draft      string   `json:"draft"`
	Candidates []string `json:"candidates"`
}

// candidateModeModelServer is a recorded OpenAI-compatible model endpoint. It
// records every tag-input payload it receives and answers each request with the
// next scripted assistant content string, so a test can assert both candidate
// visibility/order and the final tags the service returns.
type candidateModeModelServer struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	inputs  []candidateModeInput
	replies []string
}

func newCandidateModeModelServer(t *testing.T, replies ...string) *candidateModeModelServer {
	t.Helper()
	s := &candidateModeModelServer{t: t, replies: replies}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *candidateModeModelServer) handle(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		s.t.Errorf("decode model request: %v", err)
		return
	}
	if len(request.Messages) == 0 {
		s.t.Errorf("model request carried no messages")
		return
	}
	var input candidateModeInput
	if err := json.Unmarshal([]byte(request.Messages[len(request.Messages)-1].Content), &input); err != nil {
		s.t.Errorf("decode tag suggestion input: %v", err)
		return
	}

	s.mu.Lock()
	s.inputs = append(s.inputs, input)
	answer := ""
	if len(s.replies) > 0 {
		answer = s.replies[0]
		s.replies = s.replies[1:]
	}
	s.mu.Unlock()

	// The assistant content is a JSON string in the chat completion envelope;
	// json.Marshal turns the scripted JSON object text into that string literal.
	encodedAnswer, err := json.Marshal(answer)
	require.NoError(s.t, err)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, fmt.Sprintf(
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%s}}]}`,
		encodedAnswer,
	))
}

func (s *candidateModeModelServer) URL() string {
	return s.server.URL
}

func (s *candidateModeModelServer) recorded() []candidateModeInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]candidateModeInput(nil), s.inputs...)
}

// configureCandidateModeAI points the instance AI setting at the recording model.
func configureCandidateModeAI(t *testing.T, ts *TestService, endpoint string) {
	t.Helper()
	_, err := ts.Store.UpsertInstanceSetting(context.Background(), &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_AI,
		Value: &storepb.InstanceSetting_AiSetting{AiSetting: &storepb.InstanceAISetting{
			Providers: []*storepb.AIProviderConfig{{
				Id:       "candidate-model",
				Title:    "Recording Model",
				Type:     storepb.AIProviderType_OPENAI,
				Endpoint: endpoint,
				ApiKey:   "test-key",
			}},
			TextGeneration: &storepb.TextGenerationConfig{ProviderId: "candidate-model", Model: "text-model"},
		}},
	})
	require.NoError(t, err)
}

// TestSuggestTagsServerCandidateMode verifies the opt-in server candidate mode
// with two users and mixed placements: the reader sees tags from public,
// protected, their own private and the joined Space memos, but never the other
// user's private memo or a Space they have not joined. The recorded model input
// proves relevance ordering and the final response proves deduplication and
// that a reasonable new tag still survives. The explicit candidate_tags path
// keeps its legacy precedence and the flag is opt-in.
func TestSuggestTagsServerCandidateMode(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	reader, err := ts.CreateRegularUser(ctx, "candidate-reader")
	require.NoError(t, err)
	owner, err := ts.CreateRegularUser(ctx, "candidate-owner")
	require.NoError(t, err)
	readerCtx := ts.CreateUserContext(ctx, reader.ID)

	// One shared Space the reader actively joins, and one owner-only Space the
	// reader has no membership in.
	sharedSpace, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "candidate-shared-space", Title: "Shared Space"}, owner.ID)
	require.NoError(t, err)
	_, err = ts.InviteAndAcceptSpaceMember(ctx, &store.SpaceMember{
		SpaceID: sharedSpace.ID,
		UserID:  reader.ID,
		Role:    store.SpaceMemberRoleUser,
	}, owner.ID)
	require.NoError(t, err)
	ownerSpace, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "candidate-owner-space", Title: "Owner Only Space"}, owner.ID)
	require.NoError(t, err)

	createFixtureMemo := func(memo *store.Memo) {
		t.Helper()
		_, err := ts.Store.CreateMemo(ctx, memo)
		require.NoError(t, err)
	}

	createFixtureMemo(&store.Memo{
		UID: "candidate-public-travel", CreatorID: owner.ID, Content: "public travel notes", Visibility: store.Public,
		Payload: &storepb.MemoPayload{Tags: []string{"travel"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "candidate-protected-world", CreatorID: owner.ID, Content: "protected notes", Visibility: store.Protected,
		Payload: &storepb.MemoPayload{Tags: []string{"world-culture"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "candidate-shared-kyoto", CreatorID: owner.ID, Content: "kyoto planning", Visibility: store.SpaceAudience,
		SpaceID: &sharedSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"travel/kyoto", "planning"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "candidate-reader-private", CreatorID: reader.ID, Content: "reader private notes", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"my-reading"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "candidate-owner-private", CreatorID: owner.ID, Content: "secret project", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"secret-project"}},
	})
	createFixtureMemo(&store.Memo{
		UID: "candidate-owner-space-memo", CreatorID: owner.ID, Content: "owner-only space notes", Visibility: store.SpaceAudience,
		SpaceID: &ownerSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"other-space-secret"}},
	})

	// Four scripted replies, one per SuggestTags call below.
	model := newCandidateModeModelServer(t,
		`{"tags":["planning","planning","travel/kyoto","secret-project","my-reading"]}`,
		`{"tags":[],"newTag":"kyoto-food"}`,
		`{"tags":["planning"]}`,
		`{"tags":["travel","planning","travel"]}`,
	)
	configureCandidateModeAI(t, ts, model.URL())

	// 1. Opt-in server mode: candidates are visibility-correct and relevance
	// ordered for the draft "Planning a trip to Kyoto in spring".
	resp, err := ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content:   "Planning a trip to Kyoto in spring",
		UseMyTags: true,
	})
	require.NoError(t, err)
	inputs := model.recorded()
	require.Len(t, inputs, 1)
	require.Equal(t, "Planning a trip to Kyoto in spring", inputs[0].Draft)
	require.Equal(t, []string{
		"planning",     // the draft names it directly: strongest relevance
		"travel/kyoto", // its kyoto segment appears in the draft
		"my-reading",   // score tie at zero; alphabetical before travel/world
		"travel",
		"world-culture", // PROTECTED memo of another user is readable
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
	inputs = model.recorded()
	require.Len(t, inputs, 2)
	require.NotEmpty(t, inputs[1].Candidates, "server mode still supplies the readable vocabulary")
	require.Equal(t, []string{"kyoto-food"}, resp.Tags, "a reasonable new tag is allowed")

	// 3. Without the flag the request keeps the old behavior: an empty
	// vocabulary is sent and a model tag that is not a candidate is not adopted.
	resp, err = ts.Service.SuggestTags(readerCtx, &apipb.SuggestTagsRequest{
		Content: "Planning a trip",
	})
	require.NoError(t, err)
	inputs = model.recorded()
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
	inputs = model.recorded()
	require.Len(t, inputs, 4)
	require.Equal(t, []string{"travel", "planning"}, inputs[3].Candidates,
		"explicit candidates are validated and deduplicated in request order")
	require.Equal(t, []string{"travel", "planning"}, resp.Tags, "duplicate model echoes collapse")
}

// TestSuggestTagsServerCandidateModeRequiresAuth ensures the new mode is behind
// the same authenticated endpoint as the rest of SuggestTags.
func TestSuggestTagsServerCandidateModeRequiresAuth(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()

	model := newCandidateModeModelServer(t, `{"tags":["anything"]}`)
	configureCandidateModeAI(t, ts, model.URL())

	_, err := ts.Service.SuggestTags(context.Background(), &apipb.SuggestTagsRequest{
		Content:   "Planning a trip",
		UseMyTags: true,
	})
	require.Error(t, err)
	// The unauthenticated call must never reach the model.
	require.Empty(t, model.recorded())
}
