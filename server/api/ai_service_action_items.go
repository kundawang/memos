package api

import (
	"context"
	stderrors "errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/pkg/errors"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/usememos/memos/core/access"
	"github.com/usememos/memos/core/actionitem"
	"github.com/usememos/memos/core/memopayload"
	"github.com/usememos/memos/internal/ratelimit"
	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/provider/ai"
	"github.com/usememos/memos/store"
)

// ErrorInfo reasons for the action-item preview/confirm flow. The frontend
// keys its localized wording on the reason and reads the issue metadata.
const (
	reasonActionItemsBadJSON = "AI_ACTION_ITEMS_BAD_JSON"
	reasonActionItemsEmpty   = "AI_ACTION_ITEMS_EMPTY"
	reasonActionItemsTooMany = "AI_ACTION_ITEMS_TOO_MANY"
	reasonActionItemsInvalid = "AI_ACTION_ITEMS_INVALID_ITEM"
	reasonActionItemsChanged = "ACTION_ITEMS_MEMO_CHANGED"
	reasonActionItemsSelect  = "ACTION_ITEMS_INVALID_SELECTION"
)

// ExtractActionItems previews structured action items for one editable memo.
// It is read-only with respect to memo content: the model is called once and
// its parsed candidates are returned for the user to confirm.
func (s *APIService) ExtractActionItems(ctx context.Context, request *apipb.ExtractActionItemsRequest) (*apipb.ExtractActionItemsResponse, error) {
	user, err := s.fetchCurrentUser(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get current user: %v", err)
	}
	if user == nil {
		return nil, status.Errorf(codes.Unauthenticated, "user not authenticated")
	}
	memo, err := s.loadEditableActionItemsMemo(ctx, request.GetMemo(), user)
	if err != nil {
		return nil, err
	}

	setting, err := s.Store.GetInstanceAISetting(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get AI settings: %v", err)
	}
	cfg := setting.GetTextGeneration()
	if cfg.GetProviderId() == "" || cfg.GetModel() == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "text generation is not configured")
	}
	provider, err := s.resolveAIProvider(setting, cfg.GetProviderId())
	if err != nil {
		return nil, err
	}

	// The body sent to the model is bounded regardless of the memo's size.
	boundedContent, truncated := actionitem.BoundContent(memo.Content)

	// Charged last, so only a request that reaches the provider spends the budget.
	if err := s.throttleAndCharge(ratelimit.ScopeActionItemsUser, userKey(user.ID), 1); err != nil {
		return nil, err
	}

	// Exactly one generation call per preview. A malformed or semantically
	// invalid reply is diagnosed below and never triggers an automatic retry,
	// which would bill the provider a second time.
	drafts, err := ai.ExtractActionItems(ctx, provider, cfg.GetModel(), boundedContent)
	if err != nil {
		if parseErr, ok := stderrors.AsType[*ai.ActionItemsParseError](err); ok {
			slog.Warn("AI action items reply was not structured JSON",
				"operation", "extract_action_items",
				"provider", provider.ID,
				"provider_type", string(provider.Type),
				"model", cfg.GetModel(),
				"raw_excerpt", parseErr.RawExcerpt,
			)
			return nil, newActionItemsReasonError(codes.Unavailable, reasonActionItemsBadJSON,
				"the model returned action items in an unreadable format",
				map[string]string{"issue": "bad_json", "raw_excerpt": parseErr.RawExcerpt})
		}
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		failure := ai.ClassifyFailure(err)
		logAIFailure("extract_action_items", provider, cfg.GetModel(), failure)
		return nil, newAIFailureError("failed to extract action items: ", provider, failure)
	}

	candidates, err := actionitem.BuildCandidates(memo.Content, toActionItemDrafts(drafts))
	if err != nil {
		if resultErr, ok := stderrors.AsType[*actionitem.ExtractionError](err); ok {
			slog.Warn("AI action items failed candidate validation",
				"operation", "extract_action_items",
				"provider", provider.ID,
				"model", cfg.GetModel(),
				"issue", string(resultErr.Issue),
				"received", resultErr.Received,
				"limit", resultErr.Limit,
			)
			return nil, newActionItemsValidationError(resultErr)
		}
		return nil, status.Errorf(codes.Internal, "failed to validate action items: %v", err)
	}

	return &apipb.ExtractActionItemsResponse{
		Candidates:     toActionItemCandidateProtos(candidates),
		Version:        actionitem.VersionFingerprint(memo.Content),
		MemoUpdateTime: timestamppb.New(time.Unix(memo.UpdatedTs, 0)),
		Truncated:      truncated,
	}, nil
}

// ConfirmActionItems appends the selected preview candidates as a task list,
// but only while the memo still has the content the preview fingerprinted.
func (s *APIService) ConfirmActionItems(ctx context.Context, request *apipb.ConfirmActionItemsRequest) (*apipb.ConfirmActionItemsResponse, error) {
	user, err := s.fetchCurrentUser(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get current user: %v", err)
	}
	if user == nil {
		return nil, status.Errorf(codes.Unauthenticated, "user not authenticated")
	}
	if request.GetVersion() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "version is required; run the preview again")
	}
	memo, err := s.loadEditableActionItemsMemo(ctx, request.GetMemo(), user)
	if err != nil {
		return nil, err
	}

	// The version gate is the preview/confirm contract: any edit between the
	// two calls changes the content fingerprint and refuses the append. The
	// transaction below rechecks the same content atomically for the race that
	// lands after this read.
	if !actionitem.VersionMatches(request.GetVersion(), memo.Content) {
		return nil, newActionItemsChangedError(memo)
	}
	if len(request.GetItems()) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "select at least one action item")
	}
	texts := make([]string, 0, len(request.GetItems()))
	for _, item := range request.GetItems() {
		texts = append(texts, item.GetText())
	}

	newContent, appendedCount, err := actionitem.AppendChecklist(memo.Content, texts)
	if err != nil {
		if resultErr, ok := stderrors.AsType[*actionitem.ExtractionError](err); ok {
			return nil, newActionItemsSelectionError(resultErr)
		}
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if err := s.checkMemoContentQuota(ctx, memo.CreatorID, newContent); err != nil {
		return nil, err
	}

	// Rebuild the content-derived payload (tags and property, including the
	// task-list flags) exactly like the ordinary content update path: the
	// rebuilt memo must carry the NEW content before extraction.
	nextMemo := *memo
	nextMemo.Content = newContent
	if memo.Payload != nil {
		nextMemo.Payload = &storepb.MemoPayload{}
		proto.Merge(nextMemo.Payload, memo.Payload)
	}
	if err := memopayload.RebuildMemoPayload(ctx, &nextMemo, s.MarkdownService); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to rebuild memo payload: %v", err)
	}
	update := &store.UpdateMemo{
		ID:      memo.ID,
		Content: &newContent,
		Payload: nextMemo.Payload,
	}

	previousContent := memo.Content
	mutation := &store.MemoMutation{
		MemoID:              memo.ID,
		MemoCreatorID:       memo.CreatorID,
		ExpectedMemoContent: memo.Content,
		MemoUpdate:          update,
		Policy:              memoWritePolicy(user.ID, false),
	}
	if err := s.Store.ApplyMemoMutation(ctx, mutation); err != nil {
		if stderrors.Is(err, store.ErrMemoMutationConflict) {
			return nil, newActionItemsChangedError(memo)
		}
		return nil, mapMemoWriteError(err, "failed to append action items")
	}

	updatedMemo, commentContext, memoMessage, err := s.buildUpdatedMemoState(ctx, memo.ID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to build updated memo state")
	}
	// Appended text may mention users; notify best effort like a normal edit.
	s.dispatchMemoMentionNotificationsBestEffort(ctx, updatedMemo, commentContext, previousContent)
	s.dispatchMemoUpdatedSideEffects(ctx, memoMessage)

	return &apipb.ConfirmActionItemsResponse{
		Memo:          memoMessage,
		AppendedCount: int32(appendedCount),
	}, nil
}

// loadEditableActionItemsMemo resolves a memos/{uid} name and enforces that the
// caller is the active author or an instance administrator with current Space
// placement writable. This is the same edit gate UpdateMemo applies, so the
// AI never sees a memo the caller could not change.
func (s *APIService) loadEditableActionItemsMemo(ctx context.Context, name string, user *store.User) (*store.Memo, error) {
	if name == "" {
		return nil, status.Errorf(codes.InvalidArgument, "memo is required")
	}
	memoUID, err := ExtractMemoUIDFromName(name)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid memo name: %v", err)
	}
	memo, err := s.Store.GetMemo(ctx, &store.FindMemo{UID: &memoUID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get memo: %v", err)
	}
	if memo == nil {
		return nil, status.Error(codes.NotFound, "memo not found")
	}
	if !access.CanManageMemo(user, memo) {
		return nil, status.Error(codes.PermissionDenied, "permission denied")
	}
	if err := s.requireAssignedMemoWritable(ctx, memo, user); err != nil {
		return nil, err
	}
	return memo, nil
}

func toActionItemDrafts(drafts []ai.ActionItemDraft) []actionitem.Draft {
	result := make([]actionitem.Draft, 0, len(drafts))
	for _, draft := range drafts {
		result = append(result, actionitem.Draft{Text: draft.Text, SourceSnippet: draft.SourceSnippet})
	}
	return result
}

func toActionItemCandidateProtos(candidates []actionitem.Candidate) []*apipb.ActionItemCandidate {
	result := make([]*apipb.ActionItemCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, &apipb.ActionItemCandidate{
			Text:          candidate.Text,
			SourceSnippet: candidate.SourceSnippet,
		})
	}
	return result
}

// newActionItemsValidationError maps a core extraction diagnostic to a gRPC
// error with a machine-readable reason and the counts the UI/logs need.
func newActionItemsValidationError(resultErr *actionitem.ExtractionError) error {
	switch resultErr.Issue {
	case actionitem.IssueTooMany:
		return newActionItemsReasonError(codes.FailedPrecondition, reasonActionItemsTooMany,
			"the model returned more action items than the limit of "+strconv.Itoa(resultErr.Limit),
			map[string]string{
				"issue":    string(resultErr.Issue),
				"received": strconv.Itoa(resultErr.Received),
				"limit":    strconv.Itoa(resultErr.Limit),
			})
	case actionitem.IssueEmpty:
		return newActionItemsReasonError(codes.FailedPrecondition, reasonActionItemsEmpty,
			"the memo does not contain any actionable items the model could extract",
			map[string]string{"issue": string(resultErr.Issue)})
	default:
		return newActionItemsReasonError(codes.FailedPrecondition, reasonActionItemsInvalid,
			resultErr.Message,
			map[string]string{
				"issue":      string(resultErr.Issue),
				"item_index": strconv.Itoa(resultErr.ItemIndex),
				"limit":      strconv.Itoa(resultErr.Limit),
			})
	}
}

// newActionItemsSelectionError maps a bad confirmation selection (the client
// sent texts outside the validated contract) to an InvalidArgument error.
func newActionItemsSelectionError(resultErr *actionitem.ExtractionError) error {
	metadata := map[string]string{"issue": string(resultErr.Issue)}
	if resultErr.ItemIndex > 0 || resultErr.Issue == actionitem.IssueInvalid {
		metadata["item_index"] = strconv.Itoa(resultErr.ItemIndex)
	}
	if resultErr.Limit > 0 {
		metadata["limit"] = strconv.Itoa(resultErr.Limit)
	}
	return newActionItemsReasonError(codes.InvalidArgument, reasonActionItemsSelect, resultErr.Message, metadata)
}

// newActionItemsChangedError reports that the memo moved on since the preview.
// The caller must re-run the preview; nothing was appended.
func newActionItemsChangedError(memo *store.Memo) error {
	return newActionItemsReasonError(codes.FailedPrecondition, reasonActionItemsChanged,
		"the memo changed after the action items were previewed; extract the candidates again",
		map[string]string{
			"issue":               "version_changed",
			"current_update_time": time.Unix(memo.UpdatedTs, 0).UTC().Format(time.RFC3339),
			"current_version":     actionitem.VersionFingerprint(memo.Content),
		})
}

// newActionItemsReasonError builds a gRPC status carrying an ErrorInfo detail,
// the same diagnostic channel the AI provider failures use.
func newActionItemsReasonError(code codes.Code, reason, message string, metadata map[string]string) error {
	st := status.New(code, message)
	info := &errdetails.ErrorInfo{Reason: reason, Domain: errorInfoDomain, Metadata: metadata}
	detailed, err := st.WithDetails(info)
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}
