package naming

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The upstream character-set oracle.
// source: src/storage/limits.test.ts:9
var (
	oracleKey    = regexp.MustCompile(`^(\w|/|!|-|\.|\*|'|\(|\)| |&|\$|@|=|;|:|\+|,|\?)*$`)
	oracleBucket = regexp.MustCompile(`^(\w|!|-|\.|\*|'|\(|\)| |&|\$|@|=|;|:|\+|,|\?)*$`)
)

// source: src/storage/limits.test.ts:139
func TestCharsetMatchesOracle(t *testing.T) {
	for r := rune(0); r <= 0xffff; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue
		}
		v := "a" + string(r) + "b"
		if got, want := ValidKey(v), oracleKey.MatchString(v); got != want {
			t.Errorf("ValidKey(%U) = %v, want %v", r, got, want)
		}
		if got, want := ValidBucketName(v), oracleBucket.MatchString(v); got != want {
			t.Errorf("ValidBucketName(%U) = %v, want %v", r, got, want)
		}
	}
	if ValidKey("a\U0001F600b") {
		t.Errorf("ValidKey accepts an astral character")
	}
}

// source: src/storage/limits.test.ts:146
func TestValidKey(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want bool
	}{
		{"typical path", "folder/file-name_01.jpg", true},
		{"every punctuation", "file/!-*'() &$=@;:+,?name", true},
		{"underscore", "file_name", true},
		{"single slash", "/", true},
		{"1024 characters", strings.Repeat("a", 1023) + "/", true},
		{"empty", "", false},
		{"tab", "file\tname", false},
		{"newline", "file\nname", false},
		{"DEL", "file\x7f", false},
		{"percent", "file%20name", false},
		{"S3 characters to avoid", "file#[]{}^~`\"<>\\|", false},
		{"unicode", "ファイル-emoji-😀.txt", false},
	}
	for _, tt := range tests {
		if got := ValidKey(tt.key); got != tt.want {
			t.Errorf("%s: ValidKey(%q) = %v, want %v", tt.name, tt.key, got, tt.want)
		}
		err := CheckKey(tt.key)
		if got := err == nil; got != tt.want {
			t.Errorf("%s: CheckKey(%q) = %v", tt.name, tt.key, err)
		}
		if err != nil && !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s: CheckKey error = %v, want ErrInvalidKey", tt.name, err)
		}
	}
}

// source: src/storage/limits.test.ts:183
func TestValidBucketName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{strings.Repeat("a", 100), true},
		{strings.Repeat("a", 101), false},
		{"folder/name", false},
		{"", false},
		{"my bucket (1)", true},
	}
	for _, tt := range tests {
		if got := ValidBucketName(tt.name); got != tt.want {
			t.Errorf("ValidBucketName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCheckBucketName(t *testing.T) {
	tests := []struct {
		name     string
		reserved []string
		ok       bool
	}{
		{"photos", []string{"--table-s3"}, true},
		{"analytics--table-s3", []string{"--table-s3"}, false},
		{"analytics--table-s3", nil, true},
		{"photos", []string{""}, true},
		{"a/b", nil, false},
	}
	for _, tt := range tests {
		err := CheckBucketName(tt.name, tt.reserved...)
		if got := err == nil; got != tt.ok {
			t.Errorf("CheckBucketName(%q, %q) = %v, want ok %v", tt.name, tt.reserved, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalidBucketName) {
			t.Errorf("CheckBucketName(%q) error = %v, want ErrInvalidBucketName", tt.name, err)
		}
	}
}

func TestIsEmptyFolderPlaceholder(t *testing.T) {
	for key, want := range map[string]bool{
		"folder/.emptyFolderPlaceholder": true,
		".emptyFolderPlaceholder":        true,
		"folder/file.txt":                false,
	} {
		if got := IsEmptyFolderPlaceholder(key); got != want {
			t.Errorf("IsEmptyFolderPlaceholder(%q) = %v, want %v", key, got, want)
		}
	}
}

// The expected values are what the SQL functions of
// migrations/tenant/0082-inline-path-helper-functions.sql return.
func TestPathHelpers(t *testing.T) {
	tests := []struct {
		name      string
		folders   []string
		file, ext string
	}{
		{"a/b/c.png", []string{"a", "b"}, "c.png", "png"},
		{"c.png", []string{}, "c.png", "png"},
		{"archive.tar.gz", []string{}, "archive.tar.gz", "gz"},
		{"README", []string{}, "README", "README"},
		{"a/.hidden", []string{"a"}, ".hidden", "hidden"},
		{"a/trailing.", []string{"a"}, "trailing.", ""},
		{"a.b/c", []string{"a.b"}, "c", "c"},
		{"a/b/", []string{"a", "b"}, "", ""},
		{"/x", []string{""}, "x", "x"},
		{"a//b", []string{"a", ""}, "b", "b"},
	}
	for _, tt := range tests {
		if got := FolderName(tt.name); got == nil || !slices.Equal(got, tt.folders) {
			t.Errorf("FolderName(%q) = %q, want %q", tt.name, got, tt.folders)
		}
		if got := FileName(tt.name); got != tt.file {
			t.Errorf("FileName(%q) = %q, want %q", tt.name, got, tt.file)
		}
		if got := Extension(tt.name); got != tt.ext {
			t.Errorf("Extension(%q) = %q, want %q", tt.name, got, tt.ext)
		}
	}
}

func TestBackendKey(t *testing.T) {
	l := Location{Tenant: "t1", Bucket: "photos", Key: "a/b/c.png", Version: "0194f4d2-0000-7000-8000-000000000001"}
	key := l.BackendKey()
	if want := "t1/photos/a/b/c.png/0194f4d2-0000-7000-8000-000000000001"; key != want {
		t.Fatalf("BackendKey() = %q, want %q", key, want)
	}
	got, err := ParseBackendKey(key)
	if err != nil || got != l {
		t.Fatalf("ParseBackendKey(%q) = %+v, %v, want %+v", key, got, err, l)
	}
	if got, want := l.Prefix(), "t1/photos/"; got != want {
		t.Errorf("Prefix() = %q, want %q", got, want)
	}
	if got, want := (Location{Tenant: "t", Bucket: "b", Key: "k"}).BackendKey(), "t/b/k"; got != want {
		t.Errorf("BackendKey() without version = %q, want %q", got, want)
	}
}

func TestParseBackendKeyErrors(t *testing.T) {
	for _, s := range []string{"", "t", "t/b", "t/b/k", "/b/k/v", "t//k/v", "t/b/k/", "t/b//v"} {
		if _, err := ParseBackendKey(s); !errors.Is(err, ErrInvalidBackendKey) {
			t.Errorf("ParseBackendKey(%q) error = %v, want ErrInvalidBackendKey", s, err)
		}
	}
}
