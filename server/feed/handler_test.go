package feed

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
	teststore "github.com/usememos/memos/store/test"
)

// newHandlerTestService builds a feed Service backed by an isolated SQLite
// store and mounts its routes on a fresh mux.
func newHandlerTestService(t *testing.T) (*Service, *http.ServeMux, *store.Store) {
	t.Helper()
	ctx := context.Background()
	stores := teststore.NewTestingStore(ctx, t)
	t.Cleanup(func() { _ = stores.Close() })
	svc := NewService(stores, "test-secret")
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	return svc, mux, stores
}

func feedRequest(t *testing.T, mux *http.ServeMux, target, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Host = "feed.test"
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestUserFeedEnforcesLimitAndStableOrder(t *testing.T) {
	ctx := context.Background()
	_, mux, stores := newHandlerTestService(t)

	owner, err := stores.CreateUser(ctx, &store.User{
		Username: "limit-owner",
		Role:     store.RoleUser,
		Email:    "limit-owner@example.com",
	})
	require.NoError(t, err)
	_, err = stores.UpsertUserFeedSetting(ctx, owner.ID, &storepb.UserFeedUserSetting{
		Token:     "limit-token-1234",
		UpdatedTs: 1_700_000_000,
	})
	require.NoError(t, err)

	// 55 public memos with strictly increasing creation times; the feed cap is
	// 50 and the order is created_ts DESC with id DESC tie-break.
	const total = 55
	for i := range total {
		ts := int64(1_700_000_000 + i*60)
		uid := fmt.Sprintf("limit-note-%02d", i)
		_, err := stores.CreateMemo(ctx, &store.Memo{
			UID:        uid,
			CreatorID:  owner.ID,
			Content:    fmt.Sprintf("limit note number %02d", i),
			Visibility: store.Public,
			CreatedTs:  ts,
			UpdatedTs:  ts,
		})
		require.NoError(t, err)
	}

	rec := feedRequest(t, mux, "/u/limit-owner/feed.xml?key=limit-token-1234", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var doc rssDocument
	require.NoError(t, xml.Unmarshal(rec.Body.Bytes(), &doc))
	require.Len(t, doc.Channel.Items, maxFeedItems, "feed must cap at maxFeedItems")

	got := make([]string, 0, maxFeedItems)
	for _, item := range doc.Channel.Items {
		got = append(got, item.GUID.Value)
	}
	// Newest 50 survive in descending creation order: note-54 .. note-05.
	require.Len(t, got, 50)
	require.True(t, strings.HasSuffix(got[0], "/memos/limit-note-54"), "newest first: %s", got[0])
	require.True(t, strings.HasSuffix(got[49], "/memos/limit-note-05"), "oldest included is note-05: %s", got[49])
	for i, guid := range got {
		wantUID := fmt.Sprintf("limit-note-%02d", 54-i)
		require.True(t, strings.HasSuffix(guid, "/memos/"+wantUID), "order position %d: %s want %s", i, guid, wantUID)
	}
	body := rec.Body.String()
	require.Contains(t, body, "limit-note-54")
	require.Contains(t, body, "limit-note-05")
	require.NotContains(t, body, "limit-note-04", "the five oldest memos must be truncated by the cap")
	require.NotContains(t, body, "limit-note-00")
}

func TestUserFeedCapabilityFailuresAreGeneric404(t *testing.T) {
	ctx := context.Background()
	_, mux, stores := newHandlerTestService(t)

	owner, err := stores.CreateUser(ctx, &store.User{
		Username: "cap-owner",
		Role:     store.RoleUser,
		Email:    "cap-owner@example.com",
	})
	require.NoError(t, err)
	_, err = stores.CreateMemo(ctx, &store.Memo{
		UID:        "cap-public-note",
		CreatorID:  owner.ID,
		Content:    "capability marker CAP_BODY",
		Visibility: store.Public,
	})
	require.NoError(t, err)

	// No feed setting yet (default off): the address is 404.
	rec := feedRequest(t, mux, "/u/cap-owner/feed.xml?key=anything", "")
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Body.String(), "CAP_BODY")

	_, err = stores.UpsertUserFeedSetting(ctx, owner.ID, &storepb.UserFeedUserSetting{
		Token:     "correct-token-abc",
		UpdatedTs: 1_700_000_000,
	})
	require.NoError(t, err)

	// Unknown user.
	rec = feedRequest(t, mux, "/u/ghost/feed.xml?key=correct-token-abc", "")
	require.Equal(t, http.StatusNotFound, rec.Code)

	// Wrong token.
	rec = feedRequest(t, mux, "/u/cap-owner/feed.xml?key=wrong-token-xyz", "")
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Body.String(), "CAP_BODY")

	// Token via the conventional ?token= alias also works.
	rec = feedRequest(t, mux, "/u/cap-owner/feed.atom?token=correct-token-abc", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "cap-public-note")

	// Correct key on the RSS route works and emits the ETag/validation headers.
	rec = feedRequest(t, mux, "/u/cap-owner/feed.xml?key=correct-token-abc", "")
	require.Equal(t, http.StatusOK, rec.Code)
	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag)
	require.Contains(t, rec.Header().Get("Cache-Control"), "no-cache")

	// Conditional revalidation with the current ETag is 304.
	rec304 := feedRequest(t, mux, "/u/cap-owner/feed.xml?key=correct-token-abc", etag)
	require.Equal(t, http.StatusNotModified, rec304.Code)
	require.Empty(t, rec304.Body.Bytes())

	// Revoking the setting (disable) makes the same URL 404 immediately.
	require.NoError(t, stores.DeleteUserFeedSetting(ctx, owner.ID))
	rec = feedRequest(t, mux, "/u/cap-owner/feed.xml?key=correct-token-abc", "")
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Body.String(), "CAP_BODY")
}

// TestUserFeedRevokingLastMemoLeaksNothing verifies that making the only
// public memo private removes it from both a plain fetch and a conditional
// request carrying the previous ETag, and that the empty feed keeps a stable
// validator for the unchanged empty state.
func TestUserFeedRevokingLastMemoLeaksNothing(t *testing.T) {
	ctx := context.Background()
	_, mux, stores := newHandlerTestService(t)

	owner, err := stores.CreateUser(ctx, &store.User{
		Username: "revoke-owner",
		Role:     store.RoleUser,
		Email:    "revoke-owner@example.com",
	})
	require.NoError(t, err)
	_, err = stores.UpsertUserFeedSetting(ctx, owner.ID, &storepb.UserFeedUserSetting{
		Token:     "revoke-token",
		UpdatedTs: 1_700_000_000,
	})
	require.NoError(t, err)
	memo, err := stores.CreateMemo(ctx, &store.Memo{
		UID:        "revoke-only-note",
		CreatorID:  owner.ID,
		Content:    "the only public body REVOKE_SECRET",
		Visibility: store.Public,
	})
	require.NoError(t, err)

	first := feedRequest(t, mux, "/u/revoke-owner/feed.xml?key=revoke-token", "")
	require.Equal(t, http.StatusOK, first.Code)
	firstETag := first.Header().Get("ETag")
	require.Contains(t, first.Body.String(), "REVOKE_SECRET")
	require.Contains(t, first.Body.String(), "revoke-only-note")

	// Conditional revalidation while nothing changed is 304.
	unchanged := feedRequest(t, mux, "/u/revoke-owner/feed.xml?key=revoke-token", firstETag)
	require.Equal(t, http.StatusNotModified, unchanged.Code)

	// Withdraw the memo's public audience directly in the store.
	private := store.Private
	require.NoError(t, stores.UpdateMemo(ctx, &store.UpdateMemo{
		ID:         memo.ID,
		Visibility: &private,
	}))

	// Plain fetch now serves an empty feed without the body or UID.
	after := feedRequest(t, mux, "/u/revoke-owner/feed.xml?key=revoke-token", "")
	require.Equal(t, http.StatusOK, after.Code)
	require.NotEqual(t, firstETag, after.Header().Get("ETag"))
	require.NotContains(t, after.Body.String(), "REVOKE_SECRET")
	require.NotContains(t, after.Body.String(), "revoke-only-note")
	var doc rssDocument
	require.NoError(t, xml.Unmarshal(after.Body.Bytes(), &doc))
	require.Empty(t, doc.Channel.Items)

	// A conditional request with the OLD ETag must return the new empty feed
	// (200), not a 304 that would leave the reader on the leaked body.
	conditional := feedRequest(t, mux, "/u/revoke-owner/feed.xml?key=revoke-token", firstETag)
	require.Equal(t, http.StatusOK, conditional.Code)
	require.Equal(t, after.Header().Get("ETag"), conditional.Header().Get("ETag"))
	require.NotContains(t, conditional.Body.String(), "REVOKE_SECRET")

	// The new empty-feed ETag is stable and revalidates to 304.
	empty304 := feedRequest(t, mux, "/u/revoke-owner/feed.xml?key=revoke-token", after.Header().Get("ETag"))
	require.Equal(t, http.StatusNotModified, empty304.Code)
}
