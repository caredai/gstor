package storage_test

import (
	"context"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/token"
)

func TestSignedURLs(t *testing.T) {
	ctx := context.Background()
	secret := []byte("super-secret-jwt-token-with-at-least-32-characters")
	key, err := token.SecretSigningKey(secret, "HS256")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, nil)
	svc := e.service(core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u1"}}, storage.WithURLSigning(key, &token.URLVerifier{Secret: secret, Algorithm: "HS256"}))
	e.bucket(t, "b", "")
	e.upload(t, "b", "a.txt", "hello", false)

	tok, err := svc.SignURL(ctx, storage.SignURLRequest{BucketID: "b", Name: "a.txt", ExpiresIn: 60})
	if err != nil {
		t.Fatalf("SignURL() error = %v", err)
	}
	if _, _, err := svc.VerifySignedURL(tok, token.ScopeDownload, "b", "a.txt"); err != nil {
		t.Errorf("VerifySignedURL() error = %v", err)
	}
	_, _, err = svc.VerifySignedURL(tok, token.ScopeDownload, "b", "other.txt")
	wantCode(t, err, core.CodeInvalidSignature)
	_, _, err = svc.VerifySignedURL(tok, token.ScopeUpload, "b", "a.txt")
	wantCode(t, err, core.CodeInvalidSignature)
	_, _, err = svc.VerifySignedURL("garbage", token.ScopeDownload, "b", "a.txt")
	wantCode(t, err, core.CodeInvalidJWT)

	_, err = svc.SignURL(ctx, storage.SignURLRequest{BucketID: "b", Name: "missing", ExpiresIn: 60})
	wantCode(t, err, core.CodeNoSuchKey)
	_, err = svc.SignURL(ctx, storage.SignURLRequest{BucketID: "b", Name: "a.txt", ExpiresIn: 0})
	wantCode(t, err, core.CodeInvalidParameter)

	res, err := svc.SignURLs(ctx, "b", []string{"a.txt", "missing"}, 60)
	if err != nil || len(res) != 2 || res[0].Token == "" || res[1].Error == "" {
		t.Errorf("SignURLs() = %+v, %v", res, err)
	}

	up, err := svc.SignUploadURL(ctx, storage.SignUploadRequest{BucketID: "b", Name: "new.txt", OwnerID: "u1", ExpiresIn: 60})
	if err != nil {
		t.Fatalf("SignUploadURL() error = %v", err)
	}
	claims, _, err := svc.VerifySignedURL(up, token.ScopeUpload, "b", "new.txt")
	if err != nil || claims.Owner != "u1" || claims.Upsert {
		t.Errorf("VerifySignedURL(upload) = %+v, %v", claims, err)
	}
	_, err = svc.SignUploadURL(ctx, storage.SignUploadRequest{BucketID: "b", Name: "a.txt", ExpiresIn: 60})
	wantCode(t, err, core.CodeKeyAlreadyExists)
	_, err = svc.SignUploadURL(ctx, storage.SignUploadRequest{BucketID: "nope", Name: "x", ExpiresIn: 60})
	wantCode(t, err, core.CodeNoSuchBucket)
}
