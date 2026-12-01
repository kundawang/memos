package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lithammer/shortuuid/v4"
	"github.com/pkg/errors"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/usememos/memos/core/memoexport"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/store"
)

const (
	// memoImportConfirmationVersion is the claims format version.
	memoImportConfirmationVersion = 1
	// memoImportConfirmationDomain separates confirmation MACs from every
	// other HMAC the server issues (access tokens, auth hashes).
	memoImportConfirmationDomain = "memos-memo-import-confirmation-v1"
	// memoImportConfirmationTTL bounds how long a preview token may be
	// submitted. It matches the staged upload's inactivity TTL; the token is
	// only meaningful together with that process-local upload.
	memoImportConfirmationTTL = uploadTTL

	// reasonMemoImportPlanStale is the google.rpc.ErrorInfo reason on a
	// token-present commit whose plan premises no longer hold.
	reasonMemoImportPlanStale = "MEMO_IMPORT_PLAN_STALE"
)

// memoImportConfirmationClaims is the signed snapshot a plan confirmation
// token carries. The token is a compact HMAC-SHA256 signed JSON payload
// (base64url(claims) "." base64url(mac)); the signature uses the instance
// secret, the same key family as access tokens.
type memoImportConfirmationClaims struct {
	Version int `json:"v"`
	// UserID is the importing user the plan was issued for.
	UserID int32 `json:"uid"`
	// Policy is the normalized ConflictPolicy bound to the plan.
	Policy int32 `json:"pol"`
	// ArchiveSHA256 is the digest of the staged archive bytes.
	ArchiveSHA256 string `json:"sha"`
	IssuedAt      int64  `json:"iat"`
	ExpiresAt     int64  `json:"exp"`
	Nonce         string `json:"nonce"`
	// MemoVersions maps every archive memo UID to the fingerprint of the
	// instance memo observed at plan time. The empty string records that no
	// memo with that UID existed when the plan was previewed.
	MemoVersions map[string]string `json:"mv"`
}

// normalizeMemoImportPolicy applies the importer's default policy so the
// token binds the same value ImportMemoExport will use.
func normalizeMemoImportPolicy(policy apipb.ImportMemosRequest_ConflictPolicy) apipb.ImportMemosRequest_ConflictPolicy {
	if policy == apipb.ImportMemosRequest_CONFLICT_POLICY_UNSPECIFIED {
		return apipb.ImportMemosRequest_SKIP
	}
	return policy
}

// hashMemoImportArchive returns the lowercase hex SHA-256 of the staged
// archive file and rewinds it so memoexport.Read can open it with ReadAt.
func hashMemoImportArchive(file *os.File) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", errors.Wrap(err, "failed to rewind archive")
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", errors.Wrap(err, "failed to hash archive")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", errors.Wrap(err, "failed to rewind archive")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// memoVersionFingerprint digests the memo state the plan classification and
// the importer's decision depend on. It changes on any identity, ownership,
// lifecycle, placement, content, or derived-payload mutation. UpdatedTs is
// included explicitly because not every API write bumps it. A nil memo (the
// UID was absent at plan time) fingerprints to the empty string.
func memoVersionFingerprint(memo *store.Memo) string {
	if memo == nil {
		return ""
	}
	h := sha256.New()
	writeField := func(value string) {
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	spaceID := ""
	if memo.SpaceID != nil {
		spaceID = strconv.Itoa(int(*memo.SpaceID))
	}
	payloadDigest := ""
	if memo.Payload != nil {
		if raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(memo.Payload); err == nil {
			payloadSum := sha256.Sum256(raw)
			payloadDigest = hex.EncodeToString(payloadSum[:])
		}
	}
	contentSum := sha256.Sum256([]byte(memo.Content))
	writeField("memo-import-version-v1")
	writeField(strconv.Itoa(int(memo.ID)))
	writeField(memo.UID)
	writeField(strconv.Itoa(int(memo.CreatorID)))
	writeField(string(memo.RowStatus))
	writeField(string(memo.Visibility))
	writeField(strconv.FormatBool(memo.Pinned))
	writeField(spaceID)
	writeField(strconv.FormatInt(memo.UpdatedTs, 10))
	writeField(hex.EncodeToString(contentSum[:]))
	writeField(payloadDigest)
	return hex.EncodeToString(h.Sum(nil))
}

// loadMemoImportVersions fingerprints every archive UID against the current
// store state.
func (s *APIService) loadMemoImportVersions(ctx context.Context, archive *memoexport.File) (map[string]string, error) {
	existing, err := s.findMemosByUID(ctx, archive, false)
	if err != nil {
		return nil, err
	}
	versions := make(map[string]string, len(archive.Memos))
	for _, record := range archive.Memos {
		versions[record.UID] = memoVersionFingerprint(existing[record.UID])
	}
	return versions, nil
}

// signMemoImportConfirmation encodes and MACs the claims with the instance
// secret.
func (s *APIService) signMemoImportConfirmation(claims *memoImportConfirmationClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", errors.Wrap(err, "failed to encode confirmation claims")
	}
	mac := hmac.New(sha256.New, []byte(s.Secret))
	_, _ = mac.Write([]byte(memoImportConfirmationDomain))
	_, _ = mac.Write(payload)
	signature := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// parseMemoImportConfirmation verifies the token signature and decodes its
// claims. It does not check expiry or bindings; callers do.
func parseMemoImportConfirmation(token, secret string) (*memoImportConfirmationClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, errors.New("malformed confirmation token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.Wrap(err, "malformed confirmation token payload")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.Wrap(err, "malformed confirmation token signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(memoImportConfirmationDomain))
	_, _ = mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, errors.New("confirmation token signature does not match")
	}
	claims := &memoImportConfirmationClaims{}
	if err := json.Unmarshal(payload, claims); err != nil {
		return nil, errors.Wrap(err, "invalid confirmation token claims")
	}
	if claims.Version != memoImportConfirmationVersion {
		return nil, errors.Errorf("unsupported confirmation token version %d", claims.Version)
	}
	return claims, nil
}

// issueMemoImportConfirmation builds the signed plan token for a preview.
// now is injected so expiry behavior is testable.
func (s *APIService) issueMemoImportConfirmation(
	ctx context.Context,
	user *store.User,
	archive *memoexport.File,
	archiveSHA string,
	policy apipb.ImportMemosRequest_ConflictPolicy,
	now time.Time,
) (string, error) {
	if user == nil {
		return "", errors.New("user is required to issue a confirmation token")
	}
	versions, err := s.loadMemoImportVersions(ctx, archive)
	if err != nil {
		return "", err
	}
	claims := &memoImportConfirmationClaims{
		Version:       memoImportConfirmationVersion,
		UserID:        user.ID,
		Policy:        int32(normalizeMemoImportPolicy(policy)),
		ArchiveSHA256: archiveSHA,
		IssuedAt:      now.Unix(),
		ExpiresAt:     now.Add(memoImportConfirmationTTL).Unix(),
		Nonce:         shortuuid.New(),
		MemoVersions:  versions,
	}
	return s.signMemoImportConfirmation(claims)
}

// memoImportStaleError builds the FailedPrecondition refusal for a plan whose
// premises changed, carrying a stable ErrorInfo reason and the changed
// premise in metadata so clients can offer a fresh preview.
func memoImportStaleError(message, change string, metadata map[string]string) error {
	st := status.New(codes.FailedPrecondition, message)
	infoMetadata := map[string]string{"change": change}
	maps.Copy(infoMetadata, metadata)
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   reasonMemoImportPlanStale,
		Domain:   errorInfoDomain,
		Metadata: infoMetadata,
	})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// verifyMemoImportConfirmation checks the token's signed bindings against the
// caller, the staged archive, the submitted policy, and the current memo
// versions. It runs before any import write; every failure is a status error
// the RPC returns without invoking the importer.
func (s *APIService) verifyMemoImportConfirmation(
	ctx context.Context,
	user *store.User,
	archive *memoexport.File,
	archiveSHA string,
	policy apipb.ImportMemosRequest_ConflictPolicy,
	token string,
) error {
	claims, err := parseMemoImportConfirmation(token, s.Secret)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid memo import confirmation token; preview the import plan again")
	}
	if time.Now().After(time.Unix(claims.ExpiresAt, 0)) {
		return memoImportStaleError(
			"the memo import plan is stale: the confirmation token expired; preview the plan again",
			"expired", nil,
		)
	}
	if claims.UserID != user.ID {
		// The token is a capability bound to one user; never let it drive
		// another account's import.
		return status.Errorf(codes.PermissionDenied, "memo import confirmation token was issued for another user")
	}
	if claims.ArchiveSHA256 != archiveSHA {
		return memoImportStaleError(
			"the memo import plan is stale: the archive content changed after the plan was previewed; preview the plan again",
			"archive", nil,
		)
	}
	submittedPolicy := int32(normalizeMemoImportPolicy(policy))
	if claims.Policy != submittedPolicy {
		return memoImportStaleError(
			fmt.Sprintf("the memo import plan is stale: the conflict policy changed from %s to %s after preview; preview the plan with the intended policy",
				apipb.ImportMemosRequest_ConflictPolicy(claims.Policy).String(),
				apipb.ImportMemosRequest_ConflictPolicy(submittedPolicy).String()),
			"policy",
			map[string]string{
				"planned_policy":   strconv.Itoa(int(claims.Policy)),
				"submitted_policy": strconv.Itoa(int(submittedPolicy)),
			},
		)
	}
	current, err := s.loadMemoImportVersions(ctx, archive)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to re-check the import plan: %v", err)
	}
	for uid, planned := range claims.MemoVersions {
		actual := current[uid]
		if actual == planned {
			continue
		}
		change := "memo_changed"
		switch {
		case planned == "" && actual != "":
			// A memo with an archive UID the plan classified as new appeared.
			change = "memo_created"
		case planned != "" && actual == "":
			// A memo the plan counted as existing was deleted.
			change = "memo_missing"
		default:
			// Both sides are present or both absent, so the fingerprint
			// differs for another reason: content, ownership, placement,
			// lifecycle, or derived payload.
		}
		return memoImportStaleError(
			fmt.Sprintf("the memo import plan is stale: memo %s changed after the plan was previewed; review a fresh plan before importing", uid),
			change,
			map[string]string{"memo_uid": uid},
		)
	}
	return nil
}
