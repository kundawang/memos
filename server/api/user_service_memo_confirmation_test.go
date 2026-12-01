package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/usememos/memos/core/memoexport"
	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

func newConfirmationTestService(secret string) *APIService {
	return &APIService{Secret: secret}
}

func sampleConfirmationClaims() *memoImportConfirmationClaims {
	now := time.Now().Unix()
	return &memoImportConfirmationClaims{
		Version:       memoImportConfirmationVersion,
		UserID:        42,
		Policy:        int32(apipb.ImportMemosRequest_SKIP),
		ArchiveSHA256: strings.Repeat("a", 64),
		IssuedAt:      now,
		ExpiresAt:     now + 30*60,
		Nonce:         "nonce-1",
		MemoVersions:  map[string]string{"memo-a": "fp-a", "memo-b": ""},
	}
}

func TestMemoImportConfirmationTokenCodec(t *testing.T) {
	s := newConfirmationTestService("unit-secret")
	claims := sampleConfirmationClaims()

	token, err := s.signMemoImportConfirmation(claims)
	require.NoError(t, err)
	require.Contains(t, token, ".")

	parsed, err := parseMemoImportConfirmation(token, s.Secret)
	require.NoError(t, err)
	require.Equal(t, claims, parsed)

	// A token signed with another instance secret is rejected.
	_, err = parseMemoImportConfirmation(token, "other-secret")
	require.Error(t, err)

	// Appending a byte invalidates the MAC or the encoding.
	_, err = parseMemoImportConfirmation(token+"x", s.Secret)
	require.Error(t, err)

	// Flipping a signature character invalidates the MAC.
	parts := strings.Split(token, ".")
	flipped := parts[1]
	if flipped[len(flipped)-1] == 'A' {
		flipped = flipped[:len(flipped)-1] + "B"
	} else {
		flipped = flipped[:len(flipped)-1] + "A"
	}
	_, err = parseMemoImportConfirmation(parts[0]+"."+flipped, s.Secret)
	require.Error(t, err)

	for _, malformed := range []string{"", "no-dot", "a.b.c", "..", "!!!.???"} {
		_, err = parseMemoImportConfirmation(malformed, s.Secret)
		require.Error(t, err, "malformed token %q must be rejected", malformed)
	}

	// A future claims version is rejected even with a valid signature.
	future := sampleConfirmationClaims()
	future.Version = memoImportConfirmationVersion + 1
	futureToken, err := s.signMemoImportConfirmation(future)
	require.NoError(t, err)
	_, err = parseMemoImportConfirmation(futureToken, s.Secret)
	require.Error(t, err)
}

func TestMemoImportConfirmationVerifyBindingChecks(t *testing.T) {
	ctx := context.Background()
	s := newConfirmationTestService("unit-secret")
	user := &store.User{ID: 42}
	archive := &memoexport.File{}
	archiveSHA := strings.Repeat("a", 64)

	t.Run("expired token is stale before any store read", func(t *testing.T) {
		claims := sampleConfirmationClaims()
		claims.ExpiresAt = time.Now().Add(-time.Minute).Unix()
		token, err := s.signMemoImportConfirmation(claims)
		require.NoError(t, err)

		err = s.verifyMemoImportConfirmation(ctx, user, archive, archiveSHA, apipb.ImportMemosRequest_SKIP, token)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "plan is stale")
	})

	t.Run("foreign user token is denied", func(t *testing.T) {
		claims := sampleConfirmationClaims()
		token, err := s.signMemoImportConfirmation(claims)
		require.NoError(t, err)

		err = s.verifyMemoImportConfirmation(ctx, &store.User{ID: 43}, archive, archiveSHA, apipb.ImportMemosRequest_SKIP, token)
		require.Error(t, err)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("different archive digest is stale", func(t *testing.T) {
		claims := sampleConfirmationClaims()
		token, err := s.signMemoImportConfirmation(claims)
		require.NoError(t, err)

		err = s.verifyMemoImportConfirmation(ctx, user, archive, strings.Repeat("b", 64), apipb.ImportMemosRequest_SKIP, token)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "archive content changed")
	})

	t.Run("different policy is stale", func(t *testing.T) {
		claims := sampleConfirmationClaims()
		// The plan was minted with UNSPECIFIED, which normalizes to SKIP.
		claims.Policy = int32(apipb.ImportMemosRequest_SKIP)
		token, err := s.signMemoImportConfirmation(claims)
		require.NoError(t, err)

		err = s.verifyMemoImportConfirmation(ctx, user, archive, archiveSHA, apipb.ImportMemosRequest_REPLACE, token)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "conflict policy changed")

		// The same normalized policy (UNSPECIFIED on the commit means SKIP)
		// matches a SKIP-bound token; verification then reaches the memo
		// version comparison and rejects the fabricated snapshot as stale.
		err = s.verifyMemoImportConfirmation(ctx, user, archive, archiveSHA, apipb.ImportMemosRequest_CONFLICT_POLICY_UNSPECIFIED, token)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "memo-a")
	})

	t.Run("malformed token is invalid argument", func(t *testing.T) {
		err := s.verifyMemoImportConfirmation(ctx, user, archive, archiveSHA, apipb.ImportMemosRequest_SKIP, "garbage")
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func TestMemoVersionFingerprint(t *testing.T) {
	require.Equal(t, "", memoVersionFingerprint(nil))

	base := &store.Memo{
		ID:         11,
		UID:        "fixed-two-1",
		CreatorID:  7,
		RowStatus:  store.Normal,
		Visibility: store.Private,
		UpdatedTs:  1_770_000_000,
		Content:    "fixed target content",
	}
	first := memoVersionFingerprint(base)
	require.NotEmpty(t, first)
	require.Equal(t, first, memoVersionFingerprint(base), "fingerprint must be stable")

	changes := map[string]*store.Memo{
		"content":    func() *store.Memo { m := *base; m.Content = "modified content"; return &m }(),
		"pinned":     func() *store.Memo { m := *base; m.Pinned = true; return &m }(),
		"updated":    func() *store.Memo { m := *base; m.UpdatedTs = base.UpdatedTs + 1; return &m }(),
		"creator":    func() *store.Memo { m := *base; m.CreatorID = 8; return &m }(),
		"visibility": func() *store.Memo { m := *base; m.Visibility = store.Public; return &m }(),
		"rowstatus":  func() *store.Memo { m := *base; m.RowStatus = store.Archived; return &m }(),
		"space": func() *store.Memo {
			m := *base
			spaceID := int32(3)
			m.SpaceID = &spaceID
			m.Visibility = store.SpaceAudience
			return &m
		}(),
		"payload": func() *store.Memo {
			m := *base
			m.Payload = &storepb.MemoPayload{Tags: []string{"tag-a"}}
			return &m
		}(),
	}
	for name, changed := range changes {
		require.NotEqual(t, first, memoVersionFingerprint(changed), "fingerprint must change with %s", name)
	}

	// A payload with the same logical content built twice fingerprints the
	// same deterministic bytes.
	withPayload := *base
	withPayload.Payload = &storepb.MemoPayload{Tags: []string{"x"}}
	again := *base
	again.Payload = &storepb.MemoPayload{Tags: []string{"x"}}
	require.Equal(t, memoVersionFingerprint(&withPayload), memoVersionFingerprint(&again))
}
