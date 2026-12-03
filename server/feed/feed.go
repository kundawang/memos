// Package feed serves the opt-in, revocable RSS and Atom subscriptions for
// a user's currently public memos.
//
// A feed is a capability URL: it is disabled until the owner enables it, and
// the random token in the URL is the only credential. Rotating the token or
// disabling the feed invalidates every previously distributed address. The
// read endpoint never depends on a Memos session, so readers can subscribe
// with a generic reader without creating an account.
package feed

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/internal/httphandler"
	"github.com/usememos/memos/internal/random"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/server/auth"
	"github.com/usememos/memos/store"
)

const (
	// maxFeedItems bounds the number of entries a feed response may contain.
	// ListMemos applies the limit together with the stable
	// created_ts DESC, id DESC ordering.
	maxFeedItems = 50
	// tokenLength is the number of random alphanumeric characters in a token.
	tokenLength = 32
	// tokenQueryParam is the capability parameter carrying the feed secret.
	tokenQueryParam = "key"
	// tokenQueryParamAlias accepts the conventional ?token= spelling too.
	tokenQueryParamAlias = "token"
)

// Service wires feed persistence, authentication for management calls, and
// feed rendering into HTTP routes.
type Service struct {
	Store         *store.Store
	authenticator *auth.Authenticator
}

// NewService creates a feed service. The secret is the instance secret used
// to verify the access tokens and PATs presented to the management endpoints.
func NewService(storeInstance *store.Store, secret string) *Service {
	return &Service{
		Store:         storeInstance,
		authenticator: auth.NewAuthenticator(storeInstance, secret),
	}
}

// RegisterRoutes mounts the public feed routes and the authenticated
// feed-management API on mux. The routes live outside the Connect/gRPC
// gateway because they return syndication XML rather than protobuf JSON.
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /u/{username}/feed.xml", httphandler.GET(httphandler.Func(s.handleRSS), nil))
	mux.Handle("GET /u/{username}/feed.atom", httphandler.GET(httphandler.Func(s.handleAtom), nil))

	mux.Handle("GET /api/feed/settings", httphandler.Func(s.handleSettings))
	mux.Handle("POST /api/feed/enable", httphandler.Func(s.handleEnable))
	mux.Handle("POST /api/feed/rotate", httphandler.Func(s.handleRotate))
	mux.Handle("POST /api/feed/disable", httphandler.Func(s.handleDisable))
}

// settingsResponse is the owner-facing representation of the feed capability.
type settingsResponse struct {
	Enabled bool `json:"enabled"`
	// Token is the current capability secret; empty when disabled.
	Token string `json:"token,omitempty"`
	// RSSURL and AtomURL are the ready-to-subscribe addresses including the
	// capability token; empty when disabled.
	RSSURL  string `json:"rssUrl,omitempty"`
	AtomURL string `json:"atomUrl,omitempty"`
}

// handleSettings reports the caller's feed state and subscription addresses.
func (s *Service) handleSettings(w http.ResponseWriter, r *http.Request) error {
	user, err := s.currentUser(r)
	if err != nil {
		return err
	}
	feedSetting, err := s.Store.GetUserFeedSetting(r.Context(), user.ID)
	if err != nil {
		return internalFeedError(err)
	}
	return httphandler.JSON(w, http.StatusOK, newSettingsResponse(r, user, feedSetting))
}

// handleEnable turns the feed on for the caller, minting a token on first
// enable. Repeated calls while enabled return the existing addresses instead
// of rotating the token.
func (s *Service) handleEnable(w http.ResponseWriter, r *http.Request) error {
	user, err := s.currentUser(r)
	if err != nil {
		return err
	}
	feedSetting, err := s.Store.GetUserFeedSetting(r.Context(), user.ID)
	if err != nil {
		return internalFeedError(err)
	}
	if feedSetting == nil || feedSetting.GetToken() == "" {
		token, err := random.String(tokenLength)
		if err != nil {
			return internalFeedError(errors.Wrap(err, "generate feed token"))
		}
		feedSetting = &storepb.UserFeedUserSetting{
			Token:     token,
			UpdatedTs: time.Now().Unix(),
		}
		if _, err := s.Store.UpsertUserFeedSetting(r.Context(), user.ID, feedSetting); err != nil {
			return internalFeedError(err)
		}
	}
	return httphandler.JSON(w, http.StatusOK, newSettingsResponse(r, user, feedSetting))
}

// handleRotate replaces the token, immediately invalidating every old
// subscription URL, and returns the new addresses.
func (s *Service) handleRotate(w http.ResponseWriter, r *http.Request) error {
	user, err := s.currentUser(r)
	if err != nil {
		return err
	}
	feedSetting, err := s.Store.GetUserFeedSetting(r.Context(), user.ID)
	if err != nil {
		return internalFeedError(err)
	}
	if feedSetting == nil || feedSetting.GetToken() == "" {
		return &httphandler.Error{Code: http.StatusConflict, Message: "RSS feed is not enabled"}
	}
	token, err := random.String(tokenLength)
	if err != nil {
		return internalFeedError(errors.Wrap(err, "generate feed token"))
	}
	feedSetting.Token = token
	feedSetting.UpdatedTs = time.Now().Unix()
	if _, err := s.Store.UpsertUserFeedSetting(r.Context(), user.ID, feedSetting); err != nil {
		return internalFeedError(err)
	}
	return httphandler.JSON(w, http.StatusOK, newSettingsResponse(r, user, feedSetting))
}

// handleDisable revokes the feed by deleting its capability setting. Every
// existing subscription URL then answers 404.
func (s *Service) handleDisable(w http.ResponseWriter, r *http.Request) error {
	user, err := s.currentUser(r)
	if err != nil {
		return err
	}
	if err := s.Store.DeleteUserFeedSetting(r.Context(), user.ID); err != nil {
		return internalFeedError(err)
	}
	return httphandler.JSON(w, http.StatusOK, settingsResponse{Enabled: false})
}

func (s *Service) currentUser(r *http.Request) (*store.User, error) {
	user, err := s.authenticator.AuthenticateToUser(r.Context(), r.Header.Get("Authorization"), r.Header.Get("Cookie"))
	if err != nil {
		return nil, &httphandler.Error{Code: http.StatusUnauthorized, Message: "authentication required", Cause: err}
	}
	if user == nil {
		return nil, &httphandler.Error{Code: http.StatusUnauthorized, Message: "authentication required"}
	}
	return user, nil
}

func newSettingsResponse(r *http.Request, user *store.User, feedSetting *storepb.UserFeedUserSetting) settingsResponse {
	if feedSetting == nil || feedSetting.GetToken() == "" {
		return settingsResponse{Enabled: false}
	}
	rssURL, atomURL := feedURLs(r, user.Username, feedSetting.GetToken())
	return settingsResponse{
		Enabled: true,
		Token:   feedSetting.GetToken(),
		RSSURL:  rssURL,
		AtomURL: atomURL,
	}
}

// feedURLs builds the canonical subscription addresses for a user and token.
// The base is derived from the request so the addresses handed to an author
// are reachable on the exact host and port the management call used.
func feedURLs(r *http.Request, username, token string) (string, string) {
	base := externalBaseURL(r)
	escapedUsername := url.PathEscape(username)
	query := url.Values{}
	query.Set(tokenQueryParam, token)
	encodedQuery := query.Encode()
	rssURL := base + "/u/" + escapedUsername + "/feed.xml?" + encodedQuery
	atomURL := base + "/u/" + escapedUsername + "/feed.atom?" + encodedQuery
	return rssURL, atomURL
}

func externalBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := firstForwardedValue(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = strings.ToLower(proto)
	}
	return scheme + "://" + r.Host
}

func firstForwardedValue(value string) string {
	if value == "" {
		return ""
	}
	return strings.TrimSpace(strings.Split(value, ",")[0])
}

func internalFeedError(err error) error {
	return &httphandler.Error{Code: http.StatusInternalServerError, Message: "failed to build RSS feed", Cause: err}
}

func feedNotFoundError() error {
	// A generic 404 avoids revealing whether the username, token, or enabled
	// state is the mismatched part of the capability URL.
	return &httphandler.Error{Code: http.StatusNotFound, Message: "feed not found"}
}
