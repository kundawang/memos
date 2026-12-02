package api

import (
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/usememos/memos/core/tagsuggestion"
	"github.com/usememos/memos/internal/ratelimit"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/provider/ai"
	"github.com/usememos/memos/store"
)

// SuggestTags recommends existing or new tags for a memo draft.
func (s *APIService) SuggestTags(ctx context.Context, req *apipb.SuggestTagsRequest) (*apipb.SuggestTagsResponse, error) {
	user, err := s.fetchCurrentUser(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get current user")
	}
	if user == nil {
		return nil, status.Errorf(codes.Unauthenticated, "user not authenticated")
	}
	if strings.TrimSpace(req.Content) == "" || len(req.Content) > 64*1024 {
		return nil, status.Errorf(codes.InvalidArgument, "provide a nonempty draft of at most 64 KiB")
	}
	if len(req.CandidateTags) > 64 {
		return nil, status.Errorf(codes.InvalidArgument, "provide at most 64 candidate tags")
	}
	setting, err := s.Store.GetInstanceAISetting(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get AI settings")
	}
	cfg := setting.GetTextGeneration()
	if cfg.GetProviderId() == "" || cfg.GetModel() == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "text generation is not configured")
	}
	provider, err := s.resolveAIProvider(setting, cfg.ProviderId)
	if err != nil {
		return nil, err
	}
	existing, err := s.MarkdownService.ExtractTags([]byte(req.Content))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid Markdown draft")
	}
	candidates, err := s.resolveTagCandidates(ctx, user, req, existing)
	if err != nil {
		return nil, err
	}
	// Charged last, so only a request that reaches the provider spends the budget.
	if err := s.throttleAndCharge(ratelimit.ScopeSuggestTagsUser, userKey(user.ID), 1); err != nil {
		return nil, err
	}
	tags, err := ai.SuggestTags(ctx, provider, cfg.Model, req.Content, candidates)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		// The caller gets a fixed message and a reason; the cause goes to the log.
		failure := ai.ClassifyFailure(err)
		logAIFailure("suggest_tags", provider, cfg.Model, failure)
		return nil, newAIFailureError("failed to suggest tags: ", provider, failure)
	}
	tags = slices.DeleteFunc(tags, func(tag string) bool {
		return !tagsuggestion.ValidTag(tag) || slices.Contains(existing, tag)
	})
	return &apipb.SuggestTagsResponse{Tags: tags}, nil
}

// resolveTagCandidates selects the vocabulary sent to the model.
//
// A non-empty explicit candidate_tags list keeps the legacy client-supplied
// behavior and takes precedence over the server mode. A candidate the tag
// grammar rejects is dropped rather than refused, so one odd tag in a caller's
// vocabulary does not cost them every suggestion; duplicates and tags already
// in the draft are removed.
//
// With use_my_tags set and no explicit list, the candidates are derived from
// the tags of memos this caller can actually read through the canonical memo
// read scope. Without either, the vocabulary is empty, exactly as before.
func (s *APIService) resolveTagCandidates(ctx context.Context, user *store.User, req *apipb.SuggestTagsRequest, existing []string) ([]string, error) {
	if len(req.CandidateTags) > 0 {
		candidates := make([]string, 0, len(req.CandidateTags))
		for _, tag := range req.CandidateTags {
			if tagsuggestion.ValidTag(tag) && !slices.Contains(existing, tag) && !slices.Contains(candidates, tag) {
				candidates = append(candidates, tag)
			}
		}
		return candidates, nil
	}
	if !req.GetUseMyTags() {
		return nil, nil
	}
	// An authenticated caller reads PUBLIC and PROTECTED memos, their own memos
	// (including PRIVATE ones), and SPACE memos of active memberships. This is
	// the same predicate memo listings apply in SQL, so aggregation cannot see
	// another user's private memo or a Space the caller has not joined.
	scope := newMemoAccessScope(user, true)
	collector := tagsuggestion.NewCollector(s.Store)
	candidates, err := collector.Candidates(ctx, scope, req.GetContent(), existing)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to derive tag candidates: %v", err)
	}
	return candidates, nil
}
