package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// The meeting note from the task scenario: a Wednesday backup before notifying users.
const actionItemsMeetingNote = "周三项目站会纪要（2026-12-03）\n\n" +
	"1. 周三先完成数据库备份；备份成功后，再通知全体用户维护窗口提前到周四。\n" +
	"2. 周五下班前修复登录页在 Safari 下跳转失败的问题。\n" +
	"3. 整理本周的客服工单并同步给产品组。\n"

// actionItemsRecordedReply is a scripted model answer that repeats one action
// with a marker and trailing punctuation so the server-side dedupe is exercised.
const actionItemsRecordedReply = `{
  "items": [
    {"text": "- [ ] 周三先完成数据库备份", "source": "周三先完成数据库备份；备份成功后"},
    {"text": "周三先完成数据库备份。", "source": "周三先完成数据库备份；备份成功后"},
    {"text": "备份成功后通知全体用户维护窗口", "source": "备份成功后，再通知全体用户维护窗口提前到周四"},
    {"text": "周五前修复 Safari 登录跳转", "source": "周五下班前修复登录页在 Safari 下跳转失败的问题"},
    {"text": "整理本周客服工单并同步产品组", "source": "整理本周的客服工单并同步给产品组"}
  ]
}`

const (
	testReasonBadJSON = "AI_ACTION_ITEMS_BAD_JSON"
	testReasonEmpty   = "AI_ACTION_ITEMS_EMPTY"
	testReasonTooMany = "AI_ACTION_ITEMS_TOO_MANY"
	testReasonChanged = "ACTION_ITEMS_MEMO_CHANGED"
)

// recordedActionItemsServer is a fake OpenAI Chat Completions endpoint that
// replays one scripted assistant content and records how many times the model
// was called. The call count proves a failed/ambiguous reply is never retried
// automatically (which would bill the provider a second time).
type recordedActionItemsServer struct {
	t        *testing.T
	server   *httptest.Server
	calls    atomic.Int32
	mu       sync.Mutex
	lastBody map[string]any
}

func newRecordedActionItemsServer(t *testing.T, replyContent string) *recordedActionItemsServer {
	t.Helper()
	rec := &recordedActionItemsServer{t: t}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.calls.Add(1)
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		require.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))

		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		rec.mu.Lock()
		rec.lastBody = body
		rec.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		encoded, err := json.Marshal(replyContent)
		require.NoError(t, err)
		_, err = fmt.Fprintf(w, `{"id":"chatcmpl-recorded","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%s}}]}`, encoded)
		require.NoError(t, err)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

func (r *recordedActionItemsServer) callCount() int32 { return r.calls.Load() }

func (r *recordedActionItemsServer) requestBody() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastBody
}

func configureRecordedActionItemsAI(t *testing.T, ts *TestService, serverURL string) {
	t.Helper()
	_, err := ts.Store.UpsertInstanceSetting(context.Background(), &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_AI,
		Value: &storepb.InstanceSetting_AiSetting{AiSetting: &storepb.InstanceAISetting{
			Providers: []*storepb.AIProviderConfig{{
				Id:       "openai-action",
				Title:    "Recorded OpenAI",
				Type:     storepb.AIProviderType_OPENAI,
				Endpoint: serverURL + "/v1",
				ApiKey:   "sk-test",
			}},
			TextGeneration: &storepb.TextGenerationConfig{
				ProviderId: "openai-action",
				Model:      "gpt-recorded",
			},
		}},
	})
	require.NoError(t, err)
}

func createActionItemsMemo(ctx context.Context, t *testing.T, ts *TestService, content string) *apipb.Memo {
	t.Helper()
	memo, err := ts.Service.CreateMemo(ctx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{
		Content:    content,
		Visibility: apipb.Visibility_PRIVATE,
	}})
	require.NoError(t, err)
	return memo
}

func actionItemsErrorInfo(t *testing.T, err error) *errdetails.ErrorInfo {
	t.Helper()
	st, ok := status.FromError(err)
	require.True(t, ok, "expected a gRPC status error, got %v", err)
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok {
			return info
		}
	}
	require.FailNow(t, "error carries no google.rpc.ErrorInfo detail: %v", err)
	return nil
}

func candidateSelections(candidates []*apipb.ActionItemCandidate) []*apipb.ActionItemSelection {
	items := make([]*apipb.ActionItemSelection, 0, len(candidates))
	for _, candidate := range candidates {
		items = append(items, &apipb.ActionItemSelection{Text: candidate.GetText()})
	}
	return items
}

func stringPtr(s string) *string { return &s }

// actionItemsHasReason reports whether a gRPC error carries an ErrorInfo with
// the given reason. It is safe to call from worker goroutines (unlike
// require.FailNow).
func actionItemsHasReason(err error, reason string) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Reason == reason {
			return true
		}
	}
	return false
}

// TestActionItemsPreviewAndConfirm walks the happy path against a recorded
// model response: bounded body is sent, candidates are parsed/deduped with
// source snippets, nothing is written during preview, and confirmation appends
// exactly the selected checklist after the version check.
func TestActionItemsPreviewAndConfirm(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "action-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)

	rec := newRecordedActionItemsServer(t, actionItemsRecordedReply)
	configureRecordedActionItemsAI(t, ts, rec.server.URL)

	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)

	// ---- Preview ----
	preview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)
	require.Equal(t, int32(1), rec.callCount(), "preview calls the model exactly once")

	require.Len(t, preview.GetCandidates(), 4, "two of the five recorded items are duplicates")
	wantTexts := []string{
		"周三先完成数据库备份",
		"备份成功后通知全体用户维护窗口",
		"周五前修复 Safari 登录跳转",
		"整理本周客服工单并同步产品组",
	}
	for i, want := range wantTexts {
		require.Equal(t, want, preview.GetCandidates()[i].GetText(), "candidate %d", i)
	}
	// Every candidate keeps a verbatim source fragment from the memo.
	for _, candidate := range preview.GetCandidates() {
		require.NotEmpty(t, candidate.GetSourceSnippet(), candidate.GetText())
		require.Contains(t, actionItemsMeetingNote, candidate.GetSourceSnippet(), "snippet must be verbatim")
	}
	require.NotEmpty(t, preview.GetVersion())
	require.False(t, preview.GetTruncated())
	require.NotNil(t, preview.GetMemoUpdateTime())

	// The bounded body and the task contract reached the model as data.
	body := rec.requestBody()
	require.Equal(t, "gpt-recorded", body["model"])
	messages, ok := body["messages"].([]any)
	require.True(t, ok)
	require.Len(t, messages, 2)
	userMessage, ok := messages[1].(map[string]any)
	require.True(t, ok)
	userContent, ok := userMessage["content"].(string)
	require.True(t, ok)
	require.Contains(t, userContent, "周三先完成数据库备份")
	require.Contains(t, userContent, "memo_content")

	// Preview is read-only: the stored memo is untouched.
	stored, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: stringPtr(strings.TrimPrefix(memo.GetName(), "memos/"))})
	require.NoError(t, err)
	require.Equal(t, actionItemsMeetingNote, stored.Content)

	// The instance profile advertises the new capability from text generation.
	profile, err := ts.Service.GetInstanceProfile(ownerCtx, &apipb.GetInstanceProfileRequest{})
	require.NoError(t, err)
	require.True(t, profile.GetAiFeatures().GetActionItemExtraction())
	require.True(t, profile.GetAiFeatures().GetTagSuggestions())

	// ---- Confirm with every candidate selected ----
	confirmResp, err := ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: preview.GetVersion(),
		Items:   candidateSelections(preview.GetCandidates()),
	})
	require.NoError(t, err)
	require.Equal(t, int32(4), confirmResp.GetAppendedCount())

	content := confirmResp.GetMemo().GetContent()
	require.True(t, strings.HasPrefix(content, actionItemsMeetingNote), "original memo content must be preserved as the prefix")
	require.Contains(t, content, "\n\n## Action items\n\n")
	for _, want := range wantTexts {
		require.Contains(t, content, "- [ ] "+want+"\n")
	}
	// Exactly one checklist section and four task lines.
	require.Equal(t, 1, strings.Count(content, "## Action items"))
	require.Equal(t, 4, strings.Count(content, "- [ ] "))

	// The derived payload (tags/property) was rebuilt for the new task list.
	require.True(t, confirmResp.GetMemo().GetProperty().GetHasTaskList())
	require.True(t, confirmResp.GetMemo().GetProperty().GetHasIncompleteTasks())
	stored, err = ts.Store.GetMemo(ctx, &store.FindMemo{UID: stringPtr(strings.TrimPrefix(memo.GetName(), "memos/"))})
	require.NoError(t, err)
	require.Equal(t, content, stored.Content)
	require.NotNil(t, stored.Payload.GetProperty())
	require.True(t, stored.Payload.GetProperty().GetHasTaskList())
}

// TestActionItemsPreviewDiagnostics records broken model answers and asserts
// each anomalous case is a distinct, diagnosable error with no automatic retry
// and no memo write.
func TestActionItemsPreviewDiagnostics(t *testing.T) {
	ctx := context.Background()

	elevenItems := func() string {
		var items []map[string]string
		for i := 0; i < 11; i++ {
			items = append(items, map[string]string{"text": fmt.Sprintf("task %d", i), "source": "note"})
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return string(raw)
	}()

	cases := []struct {
		name       string
		reply      string
		wantCode   codes.Code
		wantReason string
		wantIssue  string
	}{
		{name: "plain prose is bad JSON", reply: "I cannot extract items from this.", wantCode: codes.Unavailable, wantReason: testReasonBadJSON, wantIssue: "bad_json"},
		{name: "truncated JSON object", reply: `{"items": [`, wantCode: codes.Unavailable, wantReason: testReasonBadJSON, wantIssue: "bad_json"},
		{name: "items wrong type", reply: `{"items":"nope"}`, wantCode: codes.Unavailable, wantReason: testReasonBadJSON, wantIssue: "bad_json"},
		{name: "missing items field", reply: `{"candidates":[]}`, wantCode: codes.Unavailable, wantReason: testReasonBadJSON, wantIssue: "bad_json"},
		{name: "empty items array", reply: `{"items":[]}`, wantCode: codes.FailedPrecondition, wantReason: testReasonEmpty, wantIssue: "empty"},
		{name: "blank only items", reply: `{"items":[{"text":"   ","source":""}]}`, wantCode: codes.FailedPrecondition, wantReason: testReasonEmpty, wantIssue: "empty"},
		{name: "over limit items", reply: elevenItems, wantCode: codes.FailedPrecondition, wantReason: testReasonTooMany, wantIssue: "too_many"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := NewTestService(t)
			defer ts.Cleanup()
			owner, err := ts.CreateRegularUser(ctx, "diag-owner-"+strings.ReplaceAll(tc.name, " ", "-"))
			require.NoError(t, err)
			ownerCtx := ts.CreateUserContext(ctx, owner.ID)

			rec := newRecordedActionItemsServer(t, tc.reply)
			configureRecordedActionItemsAI(t, ts, rec.server.URL)
			memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)

			_, err = ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
			require.Error(t, err)
			require.Equal(t, tc.wantCode, status.Code(err), "error: %v", err)
			info := actionItemsErrorInfo(t, err)
			require.Equal(t, tc.wantReason, info.Reason)
			require.Equal(t, tc.wantIssue, info.Metadata["issue"])
			if tc.wantIssue == "too_many" {
				require.Equal(t, "11", info.Metadata["received"])
				require.Equal(t, "10", info.Metadata["limit"])
			}
			if tc.wantIssue == "bad_json" {
				require.NotEmpty(t, info.Metadata["raw_excerpt"], "diagnostic carries the raw reply excerpt")
			}
			// No retry: the provider was invoked exactly once despite the bad answer.
			require.Equal(t, int32(1), rec.callCount())

			// The failed preview never wrote to the memo.
			stored, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: stringPtr(strings.TrimPrefix(memo.GetName(), "memos/"))})
			require.NoError(t, err)
			require.Equal(t, actionItemsMeetingNote, stored.Content)
		})
	}
}

// TestActionItemsConfirmConflict modifies the memo between preview and confirm
// (a concurrent editor) and asserts the confirmation is rejected with a
// structured conflict, the original/current content is not appended to, and a
// fresh preview+confirm against the new version succeeds.
func TestActionItemsConfirmConflict(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "conflict-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)

	rec := newRecordedActionItemsServer(t, actionItemsRecordedReply)
	configureRecordedActionItemsAI(t, ts, rec.server.URL)
	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)
	memoUID := memo.GetName()[len("memos/"):]

	preview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)
	oldVersion := preview.GetVersion()

	// A concurrent edit lands after the preview (the same UpdateMemo path a
	// second browser/session would use).
	concurrentContent := "并发编辑：会议结论已经被改写，行动项需要重新提取。\n"
	_, err = ts.Service.UpdateMemo(ownerCtx, &apipb.UpdateMemoRequest{
		Memo:       &apipb.Memo{Name: memo.Name, Content: concurrentContent},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content"}},
	})
	require.NoError(t, err)

	// Confirming the stale preview version is a conflict.
	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: oldVersion,
		Items:   candidateSelections(preview.GetCandidates()),
	})
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	info := actionItemsErrorInfo(t, err)
	require.Equal(t, testReasonChanged, info.Reason)
	require.Equal(t, "version_changed", info.Metadata["issue"])
	require.NotEmpty(t, info.Metadata["current_update_time"])

	// A fabricated version token is rejected the same way.
	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: "ai-action-v1:deadbeef",
		Items:   candidateSelections(preview.GetCandidates()),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, testReasonChanged, actionItemsErrorInfo(t, err).Reason)

	// The concurrent content is untouched by the rejected confirms.
	stored, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &memoUID})
	require.NoError(t, err)
	require.Equal(t, concurrentContent, stored.Content)

	// Recovery: re-preview against the changed memo (second model call) and
	// confirm the new version; the checklist appends to the current content.
	repreview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)
	require.Equal(t, int32(2), rec.callCount())
	require.NotEqual(t, oldVersion, repreview.GetVersion())

	resp, err := ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: repreview.GetVersion(),
		Items:   candidateSelections(repreview.GetCandidates()),
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(resp.GetMemo().GetContent(), concurrentContent))
	require.Contains(t, resp.GetMemo().GetContent(), "## Action items")
}

// TestActionItemsAuthorization ensures only the memo's editor can preview or
// confirm: anonymous and unrelated users are refused before any AI call.
func TestActionItemsAuthorization(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "authz-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	intruder, err := ts.CreateRegularUser(ctx, "authz-intruder")
	require.NoError(t, err)
	intruderCtx := ts.CreateUserContext(ctx, intruder.ID)

	// The AI server must never be reached for an unauthorized caller.
	rec := newRecordedActionItemsServer(t, actionItemsRecordedReply)
	configureRecordedActionItemsAI(t, ts, rec.server.URL)
	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)

	for name, callerCtx := range map[string]context.Context{
		"anonymous":  ctx,
		"other user": intruderCtx,
	} {
		_, err := ts.Service.ExtractActionItems(callerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
		require.Error(t, err, name)
		wantCode := codes.PermissionDenied
		if name == "anonymous" {
			wantCode = codes.Unauthenticated
		}
		require.Equal(t, wantCode, status.Code(err), name)

		_, err = ts.Service.ConfirmActionItems(callerCtx, &apipb.ConfirmActionItemsRequest{
			Memo:    memo.Name,
			Version: "any-version",
			Items:   []*apipb.ActionItemSelection{{Text: "task"}},
		})
		require.Error(t, err, name)
		require.Equal(t, wantCode, status.Code(err), name)
	}
	require.Equal(t, int32(0), rec.callCount(), "the model is not called for unauthorized readers")

	// The owner is allowed and gets a preview.
	preview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)
	require.NotEmpty(t, preview.GetCandidates())
}

// TestActionItemsNotConfigured reports a clear FailedPrecondition when text
// generation is not set up, without calling any provider.
func TestActionItemsNotConfigured(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "no-ai-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)

	_, err = ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "text generation is not configured")

	// Confirmation never calls the AI provider; with no preview version it is
	// rejected at the version gate rather than touching the memo.
	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: "ai-action-v1-does-not-match",
		Items:   []*apipb.ActionItemSelection{{Text: "task"}},
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, testReasonChanged, actionItemsErrorInfo(t, err).Reason)
}

// TestActionItemsConfirmValidation covers malformed confirmation selections.
func TestActionItemsConfirmValidation(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "validation-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	rec := newRecordedActionItemsServer(t, actionItemsRecordedReply)
	configureRecordedActionItemsAI(t, ts, rec.server.URL)
	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)
	preview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)

	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: preview.GetVersion(),
		Items:   nil,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: preview.GetVersion(),
		Items:   []*apipb.ActionItemSelection{{Text: strings.Repeat("长", 201)}},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	info := actionItemsErrorInfo(t, err)
	require.Equal(t, "ACTION_ITEMS_INVALID_SELECTION", info.Reason)

	// A missing version is rejected before any content work.
	_, err = ts.Service.ConfirmActionItems(ownerCtx, &apipb.ConfirmActionItemsRequest{
		Memo:  memo.Name,
		Items: []*apipb.ActionItemSelection{{Text: "task"}},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	stored, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: stringPtr(strings.TrimPrefix(memo.GetName(), "memos/"))})
	require.NoError(t, err)
	require.Equal(t, actionItemsMeetingNote, stored.Content, "invalid confirms never write")
}

// TestActionItemsConcurrentConfirmSingleAppend fires many confirms carrying the
// same preview version at once. The version gate plus the atomic expected-
// content transaction allow exactly one append; every loser gets a conflict and
// the memo ends with exactly one checklist block. This is the concurrency
// verification for preview/confirm/conflict.
func TestActionItemsConcurrentConfirmSingleAppend(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "concurrent-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	rec := newRecordedActionItemsServer(t, actionItemsRecordedReply)
	configureRecordedActionItemsAI(t, ts, rec.server.URL)
	memo := createActionItemsMemo(ownerCtx, t, ts, actionItemsMeetingNote)
	memoUID := memo.GetName()[len("memos/"):]

	preview, err := ts.Service.ExtractActionItems(ownerCtx, &apipb.ExtractActionItemsRequest{Memo: memo.Name})
	require.NoError(t, err)
	req := &apipb.ConfirmActionItemsRequest{
		Memo:    memo.Name,
		Version: preview.GetVersion(),
		Items:   candidateSelections(preview.GetCandidates()),
	}

	const goroutines = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	var successes, conflicts, unexpected atomic.Int32
	var unexpectedMu sync.Mutex
	var unexpectedErrs []error

	for range goroutines {
		wg.Go(func() {
			<-start
			resp, callErr := ts.Service.ConfirmActionItems(ownerCtx, req)
			if callErr == nil {
				if resp.GetAppendedCount() == 4 {
					successes.Add(1)
				} else {
					unexpected.Add(1)
					unexpectedMu.Lock()
					unexpectedErrs = append(unexpectedErrs, errors.Errorf("unexpected appended count %d", resp.GetAppendedCount()))
					unexpectedMu.Unlock()
				}
				return
			}
			if status.Code(callErr) == codes.FailedPrecondition && actionItemsHasReason(callErr, testReasonChanged) {
				conflicts.Add(1)
				return
			}
			unexpected.Add(1)
			unexpectedMu.Lock()
			unexpectedErrs = append(unexpectedErrs, callErr)
			unexpectedMu.Unlock()
		})
	}
	close(start)
	wg.Wait()

	require.Equal(t, int32(1), successes.Load(), "exactly one concurrent confirmation appends")
	require.Equal(t, int32(goroutines-1), conflicts.Load(), "all other confirms observe the conflict")
	require.Equal(t, int32(0), unexpected.Load(), "unexpected outcomes: %v", unexpectedErrs)

	stored, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &memoUID})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(stored.Content, "## Action items"), "no duplicated checklist section")
	require.Equal(t, 4, strings.Count(stored.Content, "- [ ] "), "exactly the four selected task lines")
	require.True(t, strings.HasPrefix(stored.Content, actionItemsMeetingNote))
}
