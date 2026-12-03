package test

// TestUserFeedFixedScenario verifies the opt-in per-author RSS/Atom feature
// end to end through the real server stack (route registration, auth, the
// gateway-free feed transport, SQLite and the markdown renderer).
//
// The fixed records are:
//   - two authors, feed-alice and feed-bob, each with an enabled feed;
//   - one Alice memo (alice-edit-note) created and then edited once;
//   - one Alice memo (alice-go-private) created public and then made private;
//   - one Bob memo (bob-kept-note) that must never appear in Alice's feed.
//
// It checks the feed body and ETag at every transition: the edited entry keeps
// its GUID while its update time changes; after the privacy withdrawal both
// the next plain fetch and a conditional request carrying the previous ETag
// return the new feed without the withdrawn body.

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	feedAlicePassword = "feed-alice-pass-1234"
	feedBobPassword   = "feed-bob-pass-1234"

	feedAliceEditUID    = "alice-edit-note"
	feedAlicePrivateUID = "alice-go-private"
	feedBobKeepUID      = "bob-kept-note"

	feedMarkerAlphaV1  = "MARKER_ALPHA_V1_EDITED_ONCE"
	feedMarkerAlphaV2  = "MARKER_ALPHA_V2_AFTER_EDIT"
	feedMarkerPrivate  = "MARKER_PRIVATE_SECRET_BODY"
	feedMarkerBob      = "MARKER_BOB_PUBLIC_BODY"
	feedETagPattern    = `^"[0-9a-f]{32}"$`
	feedSecondTickWait = 1100 * time.Millisecond
)

type feedHTTPResponse struct {
	status       int
	etag         string
	contentType  string
	cacheControl string
	body         []byte
}

type feedSettingsPayload struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	RSSURL  string `json:"rssUrl"`
	AtomURL string `json:"atomUrl"`
}

type rssFeedDocument struct {
	Channel struct {
		Items []struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
			GUID  struct {
				Value       string `xml:",chardata"`
				IsPermaLink string `xml:"isPermaLink,attr"`
			} `xml:"guid"`
			PubDate     string `xml:"pubDate"`
			Description string `xml:"description"`
		} `xml:"item"`
	} `xml:"channel"`
}

type atomFeedDocument struct {
	Entries []struct {
		ID        string `xml:"id"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
		Content   struct {
			Type string `xml:"type,attr"`
			Body string `xml:",chardata"`
		} `xml:"content"`
	} `xml:"entry"`
}

func TestUserFeedFixedScenario(t *testing.T) {
	ctx := context.Background()
	inst := bootInstance(ctx, t, instanceOptions{instanceURL: "http://localhost"})

	aliceToken := createFeedAuthor(t, inst, "", "feed-alice", "Alice Feed Author", feedAlicePassword)
	bobAdminToken := aliceToken
	bobToken := createFeedAuthor(t, inst, bobAdminToken, "feed-bob", "Bob Feed Author", feedBobPassword)

	aliceSettings := enableFeed(t, inst, aliceToken)
	bobSettings := enableFeed(t, inst, bobToken)
	require.True(t, aliceSettings.Enabled)
	require.True(t, bobSettings.Enabled)
	require.Len(t, aliceSettings.Token, 32)
	require.NotEqual(t, aliceSettings.Token, bobSettings.Token)
	require.Contains(t, aliceSettings.RSSURL, "/u/feed-alice/feed.xml?key=")
	require.Contains(t, aliceSettings.AtomURL, "/u/feed-alice/feed.atom?key=")

	// Fixed records: one memo that will be edited, one that will go private,
	// and one belonging to the second author.
	createFeedMemo(t, inst, aliceToken, feedAliceEditUID, "Alice note before edit "+feedMarkerAlphaV1)
	createFeedMemo(t, inst, aliceToken, feedAlicePrivateUID, "Alice note that becomes private "+feedMarkerPrivate)
	createFeedMemo(t, inst, bobToken, feedBobKeepUID, "Bob public note "+feedMarkerBob)

	// Initial Alice RSS feed.
	initial := feedGet(t, inst, aliceSettings.RSSURL, "")
	require.Equal(t, http.StatusOK, initial.status, "initial RSS fetch: %s", initial.body)
	require.Contains(t, initial.contentType, "application/rss+xml")
	require.Contains(t, initial.cacheControl, "no-cache")
	require.Regexp(t, regexp.MustCompile(feedETagPattern), initial.etag)
	require.Contains(t, string(initial.body), feedMarkerAlphaV1)
	require.Contains(t, string(initial.body), feedMarkerPrivate)
	require.Contains(t, string(initial.body), feedAliceEditUID)
	require.Contains(t, string(initial.body), feedAlicePrivateUID)
	require.NotContains(t, string(initial.body), feedMarkerBob, "Alice feed must not include Bob's memos")
	require.NotContains(t, string(initial.body), "/u/feed-bob/")

	var initialRSS rssFeedDocument
	require.NoError(t, xml.Unmarshal(initial.body, &initialRSS))
	initialGUID := feedItemGUID(t, initialRSS, feedAliceEditUID)
	require.Equal(t, "true", feedItemGUIDAttr(t, initialRSS, feedAliceEditUID))
	require.Equal(t, "http://127.0.0.1:"+inst.portString()+"/memos/"+feedAliceEditUID, initialGUID)
	initialPubDate := feedItemPubDate(t, initialRSS, feedAliceEditUID)
	require.NotEmpty(t, initialPubDate)

	// The initial Atom document records the v1 update time.
	initialAtom := feedGet(t, inst, aliceSettings.AtomURL, "")
	require.Equal(t, http.StatusOK, initialAtom.status)
	require.Contains(t, initialAtom.contentType, "application/atom+xml")
	var atomV1 atomFeedDocument
	require.NoError(t, xml.Unmarshal(initialAtom.body, &atomV1))
	atomUpdatedV1 := atomEntryUpdated(t, atomV1, feedAliceEditUID)
	require.NotEmpty(t, atomUpdatedV1)
	require.Contains(t, string(initialAtom.body), feedMarkerAlphaV1)

	// An unchanged conditional request with the current ETag is a 304 with no
	// body and the same validator.
	revalidated := feedGet(t, inst, aliceSettings.RSSURL, initial.etag)
	require.Equal(t, http.StatusNotModified, revalidated.status)
	require.Empty(t, revalidated.body)
	require.Equal(t, initial.etag, revalidated.etag)

	// One edit of Alice's first memo. Wait past second granularity so the
	// update timestamp is observably different. The web editor sends
	// update_time together with content so the server stamps the edit time.
	time.Sleep(feedSecondTickWait)
	patchFeedMemo(t, inst, aliceToken, feedAliceEditUID, "content,update_time", map[string]any{
		"content": "Alice note after edit " + feedMarkerAlphaV2,
	})

	// A conditional request carrying the OLD ETag must now get the full new
	// representation (200), not a 304: the body changed, so the validator changed.
	afterEditConditional := feedGet(t, inst, aliceSettings.RSSURL, initial.etag)
	require.Equal(t, http.StatusOK, afterEditConditional.status, "changed feed must not 304 the old ETag: %s", afterEditConditional.body)
	require.NotEqual(t, initial.etag, afterEditConditional.etag)
	require.Regexp(t, regexp.MustCompile(feedETagPattern), afterEditConditional.etag)
	editedBody := string(afterEditConditional.body)
	require.Contains(t, editedBody, feedMarkerAlphaV2)
	require.NotContains(t, editedBody, feedMarkerAlphaV1, "old edited content must be gone from the feed")

	// A plain fetch is byte-identical to the conditional 200 representation and
	// carries the same ETag; revalidating with the new ETag yields 304.
	afterEditPlain := feedGet(t, inst, aliceSettings.RSSURL, "")
	require.Equal(t, http.StatusOK, afterEditPlain.status)
	require.Equal(t, afterEditConditional.etag, afterEditPlain.etag)
	require.Equal(t, afterEditConditional.body, afterEditPlain.body)
	afterEdit304 := feedGet(t, inst, aliceSettings.RSSURL, afterEditPlain.etag)
	require.Equal(t, http.StatusNotModified, afterEdit304.status)
	require.Empty(t, afterEdit304.body)

	// GUID stays stable across the edit; pubDate (the RSS update time) changes.
	var editedRSS rssFeedDocument
	require.NoError(t, xml.Unmarshal(afterEditPlain.body, &editedRSS))
	require.Equal(t, initialGUID, feedItemGUID(t, editedRSS, feedAliceEditUID), "GUID must remain stable after edit")
	editedPubDate := feedItemPubDate(t, editedRSS, feedAliceEditUID)
	require.NotEqual(t, initialPubDate, editedPubDate, "RSS pubDate must reflect the edit")

	// Atom exposes the same stability/change contract via id and updated.
	afterEditAtom := feedGet(t, inst, aliceSettings.AtomURL, "")
	require.Equal(t, http.StatusOK, afterEditAtom.status)
	var atomV2 atomFeedDocument
	require.NoError(t, xml.Unmarshal(afterEditAtom.body, &atomV2))
	require.Equal(t, "http://127.0.0.1:"+inst.portString()+"/memos/"+feedAliceEditUID, atomEntryID(t, atomV2, feedAliceEditUID))
	atomUpdatedV2 := atomEntryUpdated(t, atomV2, feedAliceEditUID)
	require.NotEqual(t, atomUpdatedV1, atomUpdatedV2, "Atom updated time must change after edit")
	require.Contains(t, string(afterEditAtom.body), feedMarkerAlphaV2)

	// One privacy withdrawal: Alice makes alice-go-private PRIVATE.
	time.Sleep(feedSecondTickWait)
	patchFeedMemo(t, inst, aliceToken, feedAlicePrivateUID, "visibility", map[string]any{
		"visibility": "PRIVATE",
	})

	// The next plain fetch must not leak the withdrawn memo's body or identity.
	afterPrivacy := feedGet(t, inst, aliceSettings.RSSURL, "")
	require.Equal(t, http.StatusOK, afterPrivacy.status)
	require.NotEqual(t, afterEditPlain.etag, afterPrivacy.etag, "privacy change must change the feed ETag")
	privateFreeBody := string(afterPrivacy.body)
	require.NotContains(t, privateFreeBody, feedMarkerPrivate)
	require.NotContains(t, privateFreeBody, feedAlicePrivateUID, "withdrawn memo GUID/link must leave the feed")
	require.Contains(t, privateFreeBody, feedMarkerAlphaV2, "still-public edited memo remains")
	require.NotContains(t, privateFreeBody, feedMarkerBob)

	// A conditional request carrying the pre-withdrawal ETag must return 200
	// with the new feed, never 304 (which would let a reader keep the stale
	// body containing the now-private memo).
	afterPrivacyConditionalOldETag := feedGet(t, inst, aliceSettings.RSSURL, afterEditPlain.etag)
	require.Equal(t, http.StatusOK, afterPrivacyConditionalOldETag.status,
		"conditional request after revocation must re-send the feed: %s", afterPrivacyConditionalOldETag.body)
	require.Equal(t, afterPrivacy.etag, afterPrivacyConditionalOldETag.etag)
	require.Equal(t, afterPrivacy.body, afterPrivacyConditionalOldETag.body)
	require.NotContains(t, string(afterPrivacyConditionalOldETag.body), feedMarkerPrivate)
	require.NotContains(t, string(afterPrivacyConditionalOldETag.body), feedAlicePrivateUID)

	// The very first ETag (pre-edit, pre-withdrawal) is likewise rejected for
	// revalidation and yields the current private-free representation.
	ancientConditional := feedGet(t, inst, aliceSettings.RSSURL, initial.etag)
	require.Equal(t, http.StatusOK, ancientConditional.status)
	require.Equal(t, afterPrivacy.etag, ancientConditional.etag)
	require.NotContains(t, string(ancientConditional.body), feedMarkerPrivate)

	// Revalidating the current ETag is a clean 304.
	afterPrivacy304 := feedGet(t, inst, aliceSettings.RSSURL, afterPrivacy.etag)
	require.Equal(t, http.StatusNotModified, afterPrivacy304.status)
	require.Empty(t, afterPrivacy304.body)

	// Atom after withdrawal is also free of the private entry.
	afterPrivacyAtom := feedGet(t, inst, aliceSettings.AtomURL, "")
	require.Equal(t, http.StatusOK, afterPrivacyAtom.status)
	require.NotContains(t, string(afterPrivacyAtom.body), feedMarkerPrivate)
	require.NotContains(t, string(afterPrivacyAtom.body), feedAlicePrivateUID)

	// The second author's feed is independent and contains only Bob's memo.
	bobFeed := feedGet(t, inst, bobSettings.RSSURL, "")
	require.Equal(t, http.StatusOK, bobFeed.status)
	require.Contains(t, string(bobFeed.body), feedMarkerBob)
	require.NotContains(t, string(bobFeed.body), feedMarkerAlphaV2)
	require.NotContains(t, string(bobFeed.body), feedMarkerPrivate)

	// A wrong capability token is a generic 404 with no feed content.
	wrongKeyURL := replaceQueryKey(t, aliceSettings.RSSURL, "wrong-token-value")
	wrongToken := feedGet(t, inst, wrongKeyURL, "")
	require.Equal(t, http.StatusNotFound, wrongToken.status)
	require.NotContains(t, string(wrongToken.body), feedMarkerAlphaV2)

	// Disabling revokes the address immediately: the old URL 404s.
	status, body := inst.do(t, http.MethodPost, "/api/feed/disable", aliceToken, nil)
	require.Equal(t, http.StatusOK, status, "disable feed: %s", body)
	var disabled feedSettingsPayload
	require.NoError(t, json.Unmarshal(body, &disabled))
	require.False(t, disabled.Enabled)
	afterDisable := feedGet(t, inst, aliceSettings.RSSURL, "")
	require.Equal(t, http.StatusNotFound, afterDisable.status)
	require.NotContains(t, string(afterDisable.body), feedMarkerAlphaV2)

	// Re-enabling mints a fresh token; the old address stays dead and the new
	// one serves the current feed (the private memo is still excluded).
	reenabled := enableFeed(t, inst, aliceToken)
	require.True(t, reenabled.Enabled)
	require.NotEqual(t, aliceSettings.Token, reenabled.Token)
	oldTokenStillDead := feedGet(t, inst, aliceSettings.RSSURL, "")
	require.Equal(t, http.StatusNotFound, oldTokenStillDead.status)
	newFeed := feedGet(t, inst, reenabled.RSSURL, "")
	require.Equal(t, http.StatusOK, newFeed.status)
	require.Contains(t, string(newFeed.body), feedMarkerAlphaV2)
	require.NotContains(t, string(newFeed.body), feedMarkerPrivate)

	// Rotating the token revokes the re-enabled URL and issues another one.
	rotated := rotateFeed(t, inst, aliceToken)
	require.NotEqual(t, reenabled.Token, rotated.Token)
	rotatedOldDead := feedGet(t, inst, reenabled.RSSURL, "")
	require.Equal(t, http.StatusNotFound, rotatedOldDead.status)
	rotatedFeed := feedGet(t, inst, rotated.RSSURL, "")
	require.Equal(t, http.StatusOK, rotatedFeed.status)
	require.Contains(t, string(rotatedFeed.body), feedMarkerAlphaV2)
}

// createFeedAuthor registers a user through the public API. The first user on a
// fresh instance becomes admin and may then create the second author.
func createFeedAuthor(t *testing.T, inst *instance, adminToken, username, displayName, password string) string {
	t.Helper()
	status, body := inst.do(t, http.MethodPost, "/api/users", adminToken, map[string]any{
		"username":    username,
		"password":    password,
		"email":       username + "@example.test",
		"displayName": displayName,
	})
	require.Equal(t, http.StatusOK, status, "create author %s: %s", username, body)

	status, body = inst.do(t, http.MethodPost, "/api/auth/signin", "", map[string]any{
		"passwordCredentials": map[string]string{
			"username": username,
			"password": password,
		},
	})
	require.Equal(t, http.StatusOK, status, "sign in %s: %s", username, body)
	var signedIn struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.Unmarshal(body, &signedIn))
	require.NotEmpty(t, signedIn.AccessToken)
	return signedIn.AccessToken
}

func enableFeed(t *testing.T, inst *instance, token string) feedSettingsPayload {
	t.Helper()
	status, body := inst.do(t, http.MethodPost, "/api/feed/enable", token, nil)
	require.Equal(t, http.StatusOK, status, "enable feed: %s", body)
	var settings feedSettingsPayload
	require.NoError(t, json.Unmarshal(body, &settings))
	require.True(t, settings.Enabled)
	require.NotEmpty(t, settings.RSSURL)
	require.NotEmpty(t, settings.AtomURL)
	return settings
}

func rotateFeed(t *testing.T, inst *instance, token string) feedSettingsPayload {
	t.Helper()
	status, body := inst.do(t, http.MethodPost, "/api/feed/rotate", token, nil)
	require.Equal(t, http.StatusOK, status, "rotate feed: %s", body)
	var settings feedSettingsPayload
	require.NoError(t, json.Unmarshal(body, &settings))
	return settings
}

func createFeedMemo(t *testing.T, inst *instance, token, uid, content string) {
	t.Helper()
	status, body := inst.do(t, http.MethodPost, "/api/memos?memoId="+uid, token, map[string]any{
		"content":    content,
		"visibility": "PUBLIC",
	})
	require.Equal(t, http.StatusOK, status, "create memo %s: %s", uid, body)
}

func patchFeedMemo(t *testing.T, inst *instance, token, uid, updateMask string, patch map[string]any) {
	t.Helper()
	status, body := inst.do(t, http.MethodPatch,
		"/api/memos/"+uid+"?updateMask="+updateMask, token, patch)
	require.Equal(t, http.StatusOK, status, "patch memo %s mask %s: %s", uid, updateMask, body)
}

func feedGet(t *testing.T, inst *instance, rawURL, ifNoneMatch string) feedHTTPResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := inst.client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return feedHTTPResponse{
		status:       resp.StatusCode,
		etag:         resp.Header.Get("ETag"),
		contentType:  resp.Header.Get("Content-Type"),
		cacheControl: resp.Header.Get("Cache-Control"),
		body:         body,
	}
}

func replaceQueryKey(t *testing.T, rawURL, key string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("key", key)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func (i *instance) portString() string {
	return strings.TrimPrefix(i.baseURL, "http://127.0.0.1:")
}

func feedItemByUID(doc rssFeedDocument, uid string) *struct {
	Title string `xml:"title"`
	Link  string `xml:"link"`
	GUID  struct {
		Value       string `xml:",chardata"`
		IsPermaLink string `xml:"isPermaLink,attr"`
	} `xml:"guid"`
	PubDate     string `xml:"pubDate"`
	Description string `xml:"description"`
} {
	for i := range doc.Channel.Items {
		if strings.HasSuffix(doc.Channel.Items[i].GUID.Value, "/memos/"+uid) {
			return &doc.Channel.Items[i]
		}
	}
	return nil
}

func feedItemGUID(t *testing.T, doc rssFeedDocument, uid string) string {
	t.Helper()
	item := feedItemByUID(doc, uid)
	require.NotNil(t, item, "feed should contain memo %s", uid)
	return item.GUID.Value
}

func feedItemGUIDAttr(t *testing.T, doc rssFeedDocument, uid string) string {
	t.Helper()
	item := feedItemByUID(doc, uid)
	require.NotNil(t, item, "feed should contain memo %s", uid)
	return item.GUID.IsPermaLink
}

func feedItemPubDate(t *testing.T, doc rssFeedDocument, uid string) string {
	t.Helper()
	item := feedItemByUID(doc, uid)
	require.NotNil(t, item, "feed should contain memo %s", uid)
	return item.PubDate
}

func atomEntryByUID(doc atomFeedDocument, uid string) *struct {
	ID        string `xml:"id"`
	Published string `xml:"published"`
	Updated   string `xml:"updated"`
	Content   struct {
		Type string `xml:"type,attr"`
		Body string `xml:",chardata"`
	} `xml:"content"`
} {
	for i := range doc.Entries {
		if strings.HasSuffix(doc.Entries[i].ID, "/memos/"+uid) {
			return &doc.Entries[i]
		}
	}
	return nil
}

func atomEntryID(t *testing.T, doc atomFeedDocument, uid string) string {
	t.Helper()
	entry := atomEntryByUID(doc, uid)
	require.NotNil(t, entry, "atom feed should contain memo %s", uid)
	return entry.ID
}

func atomEntryUpdated(t *testing.T, doc atomFeedDocument, uid string) string {
	t.Helper()
	entry := atomEntryByUID(doc, uid)
	require.NotNil(t, entry, "atom feed should contain memo %s", uid)
	return entry.Updated
}
