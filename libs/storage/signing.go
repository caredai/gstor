package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/token"
)

// WithURLSigning sets the tenant's URL-signing key and the verifier of the
// tokens signed with it.
func WithURLSigning(key token.SigningKey, verifier *token.URLVerifier) Option {
	return func(s *Service) { s.signKey, s.verifier = &key, verifier }
}

var errNoSigningKey = errors.New("no URL-signing key configured")

// SignURLRequest asks for a signed download URL token.
type SignURLRequest struct {
	BucketID string
	Name     string
	// Version pins the download to one version.
	Version string
	// Transformations are image transformations the download applies.
	Transformations string
	// ExpiresIn is the lifetime in seconds.
	ExpiresIn int64
}

func (s *Service) sign(claims token.SignedURL, expiresIn int64) (string, error) {
	if s.signKey == nil {
		return "", errNoSigningKey
	}
	now := s.now()
	if err := token.CheckExpiresIn(expiresIn, now); err != nil {
		return "", core.InvalidParameter("expiresIn", err.Error()).Wrap(err)
	}
	t, err := token.SignURL(*s.signKey, claims, now, expiresIn)
	if err != nil {
		return "", fmt.Errorf("sign URL: %w", err)
	}
	return t, nil
}

// SignURL returns a token that lets anyone download an object the caller
// can read, until it expires.
func (s *Service) SignURL(ctx context.Context, r SignURLRequest) (string, error) {
	if _, err := s.FindObject(ctx, r.BucketID, r.Name, r.Version); err != nil {
		return "", err
	}
	return s.sign(token.SignedURL{
		Scope: token.ScopeDownload, URL: r.BucketID + "/" + r.Name,
		VersionID: r.Version, Transformations: r.Transformations,
	}, r.ExpiresIn)
}

// SignedURLResult is one entry of SignURLs: a token, or why there is none.
type SignedURLResult struct {
	Name  string
	Token string
	Error string
}

// MaxLookupBatch is the most keys looked up in one query.
const MaxLookupBatch = 1000

// SignURLs signs download URLs for the names the caller can read.
func (s *Service) SignURLs(ctx context.Context, bucketID string, names []string, expiresIn int64) ([]SignedURLResult, error) {
	found := make(map[string]bool, len(names))
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		for i := 0; i < len(names); i += MaxLookupBatch {
			objs, err := tx.FindCurrent(ctx, bucketID, names[i:min(i+MaxLookupBatch, len(names))], core.LockNone)
			if err != nil {
				return err
			}
			for _, o := range objs {
				found[o.Name] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]SignedURLResult, len(names))
	for i, name := range names {
		out[i].Name = name
		if !found[name] {
			out[i].Error = "Either the object does not exist or you do not have access to it"
			continue
		}
		t, err := s.sign(token.SignedURL{Scope: token.ScopeDownload, URL: bucketID + "/" + name}, expiresIn)
		if err != nil {
			return nil, err
		}
		out[i].Token = t
	}
	return out, nil
}

// SignUploadRequest asks for a signed upload URL token.
type SignUploadRequest struct {
	BucketID string
	Name     string
	OwnerID  string
	Upsert   bool
	// ContentType, ContentLength and UserMetadata describe the upload to
	// come for the caller's insert policies.
	ContentType   string
	ContentLength int64
	UserMetadata  map[string]any
	ExpiresIn     int64
}

// SignUploadURL returns a token that lets anyone upload to a key the caller
// could write, until it expires. The upload is recorded as the caller's.
func (s *Service) SignUploadURL(ctx context.Context, r SignUploadRequest) (string, error) {
	if err := checkKey(r.Name); err != nil {
		return "", err
	}
	w := core.ObjectWrite{
		BucketID: r.BucketID, Name: r.Name, OwnerID: r.OwnerID,
		Metadata:     core.ObjectMetadata{Mimetype: r.ContentType, ContentLength: r.ContentLength, Size: r.ContentLength},
		UserMetadata: r.UserMetadata,
	}
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.FindBucket(ctx, r.BucketID, core.LockNone); err != nil {
			return err
		}
		return s.canWrite(ctx, tx, w, r.Upsert)
	})
	if err != nil {
		return "", err
	}
	return s.sign(token.SignedURL{
		Scope: token.ScopeUpload, URL: r.BucketID + "/" + r.Name, Owner: r.OwnerID, Upsert: r.Upsert,
	}, r.ExpiresIn)
}

// VerifySignedURL checks that t authorizes scope on the object and returns
// its claims and expiry. The request it authorizes then runs in the service
// scope, as the token's owner.
func (s *Service) VerifySignedURL(t string, scope token.Scope, bucketID, name string) (token.SignedURL, time.Time, error) {
	if s.verifier == nil {
		return token.SignedURL{}, time.Time{}, errNoSigningKey
	}
	claims, exp, err := s.verifier.VerifySignedURL(t, scope, bucketID+"/"+name, s.now())
	switch {
	case err == nil:
		return claims, exp, nil
	case errors.Is(err, token.ErrInvalidSignature):
		msg := strings.TrimPrefix(strings.TrimPrefix(err.Error(), token.ErrInvalidSignature.Error()), ": ")
		return token.SignedURL{}, time.Time{}, core.InvalidSignature(msg).Wrap(err)
	default:
		msg := strings.TrimPrefix(strings.TrimPrefix(err.Error(), token.ErrInvalidToken.Error()), ": ")
		return token.SignedURL{}, time.Time{}, core.InvalidJWT(msg).Wrap(err)
	}
}
