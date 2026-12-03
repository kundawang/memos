package feed

import (
	"context"
	"crypto/subtle"
	"net/http"

	"github.com/pkg/errors"

	"github.com/usememos/memos/store"
)

// handleRSS serves the RSS 2.0 subscription document.
func (s *Service) handleRSS(w http.ResponseWriter, r *http.Request) error {
	return s.serveFeed(w, r, formatRSS)
}

// handleAtom serves the Atom 1.0 subscription document.
func (s *Service) handleAtom(w http.ResponseWriter, r *http.Request) error {
	return s.serveFeed(w, r, formatAtom)
}

// serveFeed authorizes the capability URL, builds the current feed, and handles
// ETag revalidation. The feed is always rebuilt from the current database
// state before the conditional check, so a memo that lost its public audience
// is absent from the new body and its changed ETag defeats a stale 304.
func (s *Service) serveFeed(w http.ResponseWriter, r *http.Request, format feedFormat) error {
	ctx := r.Context()
	username := r.PathValue("username")
	key := r.URL.Query().Get(tokenQueryParam)
	if key == "" {
		key = r.URL.Query().Get(tokenQueryParamAlias)
	}

	user, err := s.Store.GetUser(ctx, &store.FindUser{Username: &username})
	if err != nil {
		return internalFeedError(errors.Wrap(err, "find feed owner"))
	}
	if user == nil {
		return feedNotFoundError()
	}
	feedSetting, err := s.Store.GetUserFeedSetting(ctx, user.ID)
	if err != nil {
		return internalFeedError(err)
	}
	if feedSetting == nil || feedSetting.GetToken() == "" {
		return feedNotFoundError()
	}
	// Constant-time comparison keeps token guessing timing-independent.
	if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(feedSetting.GetToken())) != 1 {
		return feedNotFoundError()
	}

	body, err := s.buildFeed(ctx, r, user, feedSetting.GetToken(), feedSetting.GetUpdatedTs(), format)
	if err != nil {
		return internalFeedError(err)
	}

	etag := feedETag(body)
	headers := w.Header()
	headers.Set("Content-Type", contentTypeFor(format))
	// no-cache forces every reader to revalidate with the ETag; the private
	// directive keeps the per-author capability out of shared caches.
	headers.Set("Cache-Control", "private, no-cache")
	headers.Set("ETag", etag)

	if matchIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body)
	return err
}

// buildFeed loads the owner's current public memos within the item cap,
// batch-loads their attachments, renders safe entries, and serializes the
// requested dialect.
func (s *Service) buildFeed(
	ctx context.Context,
	r *http.Request,
	user *store.User,
	token string,
	feedUpdatedTs int64,
	format feedFormat,
) ([]byte, error) {
	limit := maxFeedItems
	normalStatus := store.Normal
	memos, err := s.Store.ListMemos(ctx, &store.FindMemo{
		CreatorID:       &user.ID,
		RowStatus:       &normalStatus,
		VisibilityList:  []store.Visibility{store.Public},
		Access:          &store.MemoAccessScope{AllowPublic: true},
		ExcludeComments: true,
		Limit:           &limit,
	})
	if err != nil {
		return nil, errors.Wrap(err, "list public memos for feed")
	}

	memoIDs := make([]int32, 0, len(memos))
	for _, memo := range memos {
		memoIDs = append(memoIDs, memo.ID)
	}
	attachmentsByMemo := make(map[int32][]*store.Attachment)
	if len(memoIDs) > 0 {
		attachments, err := s.Store.ListAttachments(ctx, &store.FindAttachment{MemoIDList: memoIDs})
		if err != nil {
			return nil, errors.Wrap(err, "list feed attachments")
		}
		for _, attachment := range attachments {
			if attachment.MemoID != nil {
				attachmentsByMemo[*attachment.MemoID] = append(attachmentsByMemo[*attachment.MemoID], attachment)
			}
		}
	}

	instanceTitle := defaultInstanceTitle
	if general, err := s.Store.GetInstanceGeneralSetting(ctx); err == nil &&
		general != nil && general.GetCustomProfile() != nil && general.GetCustomProfile().GetTitle() != "" {
		instanceTitle = general.GetCustomProfile().GetTitle()
	}

	baseURL := externalBaseURL(r)
	rssURL, atomURL := feedURLs(r, user.Username, token)
	selfURL := rssURL
	if format == formatAtom {
		selfURL = atomURL
	}

	ownerName := displayName(user)
	model := &feedModel{
		Format:           format,
		BaseURL:          baseURL,
		SelfURL:          selfURL,
		OwnerName:        ownerName,
		OwnerUsername:    user.Username,
		InstanceTitle:    instanceTitle,
		ChannelUpdatedTs: feedUpdatedTs,
		Items:            make([]*feedItem, 0, len(memos)),
	}

	for _, memo := range memos {
		allowedAttachmentUIDs := make(map[string]struct{})
		for _, attachment := range attachmentsByMemo[memo.ID] {
			if attachment.UID != "" {
				allowedAttachmentUIDs[attachment.UID] = struct{}{}
			}
		}
		htmlContent, summary, err := renderMemoHTML(memo.Content, baseURL, allowedAttachmentUIDs)
		if err != nil {
			return nil, errors.Wrapf(err, "render feed memo %s", memo.UID)
		}
		if memo.UpdatedTs > model.ChannelUpdatedTs {
			model.ChannelUpdatedTs = memo.UpdatedTs
		}
		model.Items = append(model.Items, &feedItem{
			MemoUID:    memo.UID,
			Title:      itemTitle(memo.Content),
			HTML:       htmlContent,
			Summary:    summary,
			AuthorName: ownerName,
			CreatedTs:  memo.CreatedTs,
			UpdatedTs:  memo.UpdatedTs,
		})
	}

	return renderFeed(model)
}

const defaultInstanceTitle = "Memos"
