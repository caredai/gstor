package s3xml

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func str(s string) *string { return &s }

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return strings.TrimPrefix(string(b), Declaration)
}

func TestMarshal(t *testing.T) {
	ts := time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		v    any
		want string
	}{
		{
			ListBucketResultV2{
				Name: "b", Contents: []Object{{Key: "a&b", LastModified: TimePtr(ts), ETag: `"e"`, Size: 3, StorageClass: StorageClassStandard}},
				MaxKeys: 1000, KeyCount: 2, CommonPrefixes: []CommonPrefix{{"f/"}}, Delimiter: str("/"), NextContinuationToken: "tok",
			},
			`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>b</Name><Prefix></Prefix>` +
				`<Contents><Key>a&amp;b</Key><LastModified>2026-07-16T00:00:00.000Z</LastModified><ETag>&#34;e&#34;</ETag><Size>3</Size><StorageClass>STANDARD</StorageClass></Contents>` +
				`<IsTruncated>false</IsTruncated><MaxKeys>1000</MaxKeys><Delimiter>/</Delimiter><KeyCount>2</KeyCount>` +
				`<CommonPrefixes><Prefix>f/</Prefix></CommonPrefixes><NextContinuationToken>tok</NextContinuationToken></ListBucketResult>`,
		},
		{
			ListAllMyBucketsResult{},
			`<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult>`,
		},
		{
			ListAllMyBucketsResult{Buckets: []Bucket{{Name: "x", CreationDate: TimePtr(ts)}}, ContinuationToken: "eA==", Prefix: str("")},
			`<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets><Bucket><Name>x</Name><CreationDate>2026-07-16T00:00:00.000Z</CreationDate></Bucket></Buckets><ContinuationToken>eA==</ContinuationToken><Prefix></Prefix></ListAllMyBucketsResult>`,
		},
		{VersioningConfiguration{}, `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></VersioningConfiguration>`},
		{LocationConstraint{Region: "us-east-1"}, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`},
		{Tagging{}, `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet></TagSet></Tagging>`},
		{
			DeleteResult{Deleted: []DeletedObject{{"a"}}, Errors: []DeleteError{{Key: str("b"), Code: "AccessDenied", Message: "Access Denied"}}},
			`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Deleted><Key>a</Key></Deleted><Error><Key>b</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>`,
		},
		{
			ListPartsResult{Bucket: "b", Key: "k", UploadID: "u", MaxParts: 1, IsTruncated: true, NextPartNumberMarker: new(int), Parts: []Part{{PartNumber: 1, Size: 5}}},
			`<ListPartsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Bucket>b</Bucket><Key>k</Key><UploadId>u</UploadId><NextPartNumberMarker>0</NextPartNumberMarker><MaxParts>1</MaxParts><IsTruncated>true</IsTruncated><Part><PartNumber>1</PartNumber><Size>5</Size></Part></ListPartsResult>`,
		},
		// source: src/http/routes/s3/error-handler.test.ts:13 (unnamespaced)
		{
			Error{Resource: "public/object", Code: "RequestTimeTooSkewed", Message: "m", ServerTime: TimePtr(ts)},
			`<Error><Resource>public/object</Resource><Code>RequestTimeTooSkewed</Code><Message>m</Message><ServerTime>2026-07-16T00:00:00.000Z</ServerTime></Error>`,
		},
	}
	for _, tt := range tests {
		if got := marshal(t, tt.v); got != tt.want {
			t.Errorf("Marshal(%T)\n got = %s\nwant = %s", tt.v, got, tt.want)
		}
	}
}

// source: src/http/routes/s3/error-handler.test.ts:32
func TestErrorResource(t *testing.T) {
	for in, want := range map[string]string{
		"/s3/public/object": "public/object", "/s3/public/object?uploads": "public/object", "/s3/bucket/s3/key": "bucket/s3/key",
		"/s3/public/object/": "public/object", "/s3": "", "/s3/": "", "": "",
	} {
		if got := ErrorResource(in, "/s3"); got != want {
			t.Errorf("ErrorResource(%q) = %q, want = %q", in, got, want)
		}
	}
}

func TestEncodeKey(t *testing.T) {
	if got := EncodeKey("a b/c!(*)'~é", EncodingURL); got != "a%20b%2Fc%21%28%2A%29%27~%C3%A9" {
		t.Errorf("EncodeKey = %q", got)
	}
	if got := EncodeKey("a b", ""); got != "a b" {
		t.Errorf("EncodeKey(no encoding) = %q", got)
	}
	if EncodeKeyPtr(nil, EncodingURL) != nil || *EncodeKeyPtr(str(" "), EncodingURL) != "%20" {
		t.Error("EncodeKeyPtr")
	}
}

func TestDecode(t *testing.T) {
	var c CompleteMultipartUpload
	body := "\uFEFF<?xml version=\"1.0\"?><!-- c --><CompleteMultipartUpload xmlns=\"" + Namespace + "\">" +
		"<Part><PartNumber>1</PartNumber><ETag>\"a\"</ETag></Part><Part><PartNumber>3</PartNumber><ETag>b</ETag></Part></CompleteMultipartUpload>\n"
	if err := Decode(strings.NewReader(body), "CompleteMultipartUpload", &c); err != nil {
		t.Fatalf("Decode = %v", err)
	}
	if len(c.Parts) != 2 || *c.Parts[0].ETag != `"a"` || *c.Parts[1].PartNumber != 3 || c.Check() != nil {
		t.Errorf("Decode = %+v", c)
	}

	var d Delete
	if err := Decode(strings.NewReader(`<Delete><Object><Key>a</Key></Object><Object><Key></Key><VersionId>v</VersionId></Object><Quiet>true</Quiet></Delete>`), "Delete", &d); err != nil {
		t.Fatalf("Decode(Delete) = %v", err)
	}
	if len(d.Objects) != 2 || *d.Objects[0].Key != "a" || *d.Objects[1].Key != "" || *d.Objects[1].VersionID != "v" || !d.Quiet {
		t.Errorf("Decode(Delete) = %+v", d)
	}

	if err := Decode(strings.NewReader(`<Other/>`), "Delete", &d); !errors.Is(err, ErrUnexpectedRoot) {
		t.Errorf("Decode(wrong root) = %v", err)
	}
}

// source: src/http/plugins/xml.test.ts:407
func TestDecodeMalformed(t *testing.T) {
	for _, payload := range []string{
		"", "  ",
		"<CompleteMultipartUpload><Part></CompleteMultipartUpload>",
		"<First/><Root/>",
		"<Root/><Root/>",
		"<!DOCTYPE Root><Root/>",
		`<!DOCTYPE Root [<!ENTITY value "expanded">]><Root>&value;</Root>`,
		`<!DOCTYPE Root [<!ENTITY value SYSTEM "file:///etc/passwd">]><Root>&value;</Root>`,
		"<Root>&bogus;</Root>",
		`<Root xmlns="urn:a&b"/>`,
		"<Root><!-- data</Root>",
		"<Root><![CDATA[data</Root>",
		"<Root><?pi data</Root>",
		"<Root>&#0;</Root>",
		"<Root>&#xD800;</Root>",
		"<Root>&#xFFFF;</Root>",
		"<Root>&#x110000;</Root>",
		"<Root>&#x;</Root>",
		"<Root>\x00</Root>",
		`<Root value="&bare&amp;"/>`,
		"<Root/>text",
	} {
		var v struct{}
		if err := Decode(strings.NewReader(payload), "Root", &v); !errors.Is(err, ErrMalformedXML) {
			t.Errorf("Decode(%q) = %v, want = ErrMalformedXML", payload, err)
		}
	}
	// source: src/http/plugins/xml.test.ts:472
	nested := func(depth int) string {
		return strings.Repeat("<Node>", depth) + "value" + strings.Repeat("</Node>", depth)
	}
	var v struct{}
	if err := Decode(strings.NewReader(nested(101)), "Node", &v); err != nil {
		t.Errorf("Decode(depth 101) = %v", err)
	}
	if err := Decode(strings.NewReader(nested(102)), "Node", &v); !errors.Is(err, ErrMalformedXML) {
		t.Errorf("Decode(depth 102) = %v", err)
	}
}

func TestCompleteCheck(t *testing.T) {
	// source: src/test/s3-protocol.test.ts:1938
	for _, n := range []string{"   ", "", "Infinity", strings.Repeat("9", 400), "1.5"} {
		var c CompleteMultipartUpload
		err := Decode(strings.NewReader("<CompleteMultipartUpload><Part><PartNumber>"+n+"</PartNumber><ETag>a</ETag></Part></CompleteMultipartUpload>"), "CompleteMultipartUpload", &c)
		if !errors.Is(err, ErrInvalidPart) {
			t.Errorf("PartNumber %q: got = %v, want = %v", n, err, ErrInvalidPart)
		}
	}
	n := func(i int) *int { return &i }
	tests := []struct {
		parts []CompletedPart
		want  error
	}{
		{nil, nil},
		{[]CompletedPart{{n(1), str("a")}, {n(2), str("b")}}, nil},
		{[]CompletedPart{{n(2), str("a")}, {n(1), str("b")}}, ErrInvalidPartOrder},
		{[]CompletedPart{{n(1), str("a")}, {n(1), str("b")}}, ErrInvalidPartOrder},
		{[]CompletedPart{{n(0), str("a")}}, ErrInvalidPart},
		{[]CompletedPart{{n(10001), str("a")}}, ErrInvalidPart},
		{[]CompletedPart{{n(1), nil}}, ErrInvalidPart},
		{[]CompletedPart{{nil, str("a")}}, ErrInvalidPart},
	}
	for _, tt := range tests {
		if err := (CompleteMultipartUpload{Parts: tt.parts}).Check(); !errors.Is(err, tt.want) {
			t.Errorf("Check(%v) = %v, want = %v", tt.parts, err, tt.want)
		}
	}
}

// source: src/storage/protocols/s3/s3-handler.ts:221
func TestVersioningCheck(t *testing.T) {
	tests := []struct {
		body       string
		wantStatus string
		want       VersioningError
	}{
		{`<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`, "Enabled", VersioningOK},
		{`<VersioningConfiguration xmlns="` + Namespace + `">  <Status>Suspended</Status>  <MfaDelete>Disabled</MfaDelete> </VersioningConfiguration>`, "Suspended", VersioningOK},
		{`<VersioningConfiguration/>`, "", VersioningMissingStatus},
		{`<VersioningConfiguration>   </VersioningConfiguration>`, "", VersioningMissingStatus},
		{`<VersioningConfiguration>text</VersioningConfiguration>`, "", VersioningMalformed},
		{`<VersioningConfiguration><Status>enabled</Status></VersioningConfiguration>`, "", VersioningMalformed},
		{`<VersioningConfiguration><Status>Enabled</Status><Status>Enabled</Status></VersioningConfiguration>`, "", VersioningMalformed},
		{`<VersioningConfiguration><Status>Enabled</Status><Other/></VersioningConfiguration>`, "", VersioningMalformed},
		{`<VersioningConfiguration><Status>Enabled</Status><MfaDelete>Enabled</MfaDelete></VersioningConfiguration>`, "", VersioningMfaDelete},
		{`<VersioningConfiguration><MfaDelete>Maybe</MfaDelete></VersioningConfiguration>`, "", VersioningMalformed},
		{`<VersioningConfiguration><MfaDelete>Disabled</MfaDelete></VersioningConfiguration>`, "", VersioningMissingStatus},
	}
	for _, tt := range tests {
		var r VersioningRequest
		if err := Decode(strings.NewReader(tt.body), "VersioningConfiguration", &r); err != nil {
			t.Fatalf("Decode(%q) = %v", tt.body, err)
		}
		status, got := r.Check()
		if status != tt.wantStatus || got != tt.want {
			t.Errorf("Check(%q) = %q, %v, want = %q, %v", tt.body, status, got, tt.wantStatus, tt.want)
		}
	}
}
