package lifecycle

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// S3Namespace is the XML namespace of S3 documents.
const S3Namespace = "http://s3.amazonaws.com/doc/2006-03-01/"

// maxSafeInteger is the largest integer S3 clients written in JavaScript can
// represent exactly; larger numbers are rejected like non-numbers.
const maxSafeInteger = 1<<53 - 1

var (
	s3RuleElements        = []string{"ID", "Status", "Filter", "NoncurrentVersionExpiration"}
	s3UnsupportedElements = []string{"AbortIncompleteMultipartUpload", "Expiration", "NoncurrentVersionTransition", "Prefix", "Transition"}
	s3FilterElements      = []string{"And", "ObjectSizeGreaterThan", "ObjectSizeLessThan", "Prefix", "Tag"}
)

// ParseS3 reads a PutBucketLifecycleConfiguration document and returns the
// normalized configuration. Errors are *ValidationError; an unsupported S3
// feature is CategoryInvalidRequest, so clients can tell it from a malformed
// document.
func ParseS3(r io.Reader) (Configuration, error) {
	root, err := parseXML(r)
	if err != nil {
		return Configuration{}, malformed("Invalid XML payload: %v", err)
	}
	if root.name != "LifecycleConfiguration" {
		return Configuration{}, malformed("Lifecycle configuration contains unsupported field %s", root.name)
	}
	if !root.isObject() {
		return Configuration{}, malformed("LifecycleConfiguration must be an object")
	}
	if k, ok := root.unknownKey("Rule", "$"); ok {
		return Configuration{}, malformed("LifecycleConfiguration contains unsupported field %s", k)
	}
	if err := checkNamespace(root, "LifecycleConfiguration"); err != nil {
		return Configuration{}, err
	}
	nodes := root.childrenNamed("Rule")
	if err := checkRuleCount(len(nodes)); err != nil {
		return Configuration{}, err
	}
	rules := make([]Rule, len(nodes))
	for i, node := range nodes {
		if rules[i], err = parseS3Rule(node, i+1); err != nil {
			return Configuration{}, err
		}
	}
	return finishRules(rules)
}

func parseS3Rule(node *xmlNode, n int) (Rule, error) {
	if !node.isObject() {
		return Rule{}, malformed("Rule %d must be an object", n)
	}
	if unknown := node.unknownKeys(append(slices.Clone(s3RuleElements), "$")...); len(unknown) > 0 {
		hint := ""
		if unknown[0] == "Prefix" {
			hint = "; use Filter instead"
		}
		msg := fmt.Sprintf("Rule %d contains unsupported element %s%s", n, unknown[0], hint)
		for _, k := range unknown {
			if !slices.Contains(s3UnsupportedElements, k) {
				return Rule{}, malformed("%s", msg)
			}
		}
		return Rule{}, invalidRequest("%s", msg)
	}
	if err := checkNamespace(node, fmt.Sprintf("Rule %d", n)); err != nil {
		return Rule{}, err
	}
	expiration := node.childrenNamed("NoncurrentVersionExpiration")
	if len(expiration) == 0 {
		return Rule{}, invalidRequest("Rule %d must contain NoncurrentVersionExpiration", n)
	}
	filter := node.childrenNamed("Filter")
	if len(filter) == 0 {
		return Rule{}, malformed("Rule %d must contain Filter", n)
	}

	var id string
	if ids := node.childrenNamed("ID"); len(ids) > 0 {
		text, ok := leafText(ids)
		if !ok {
			return Rule{}, malformed("Rule %d ID must be a string", n)
		}
		var err error
		if id, err = checkRuleID(text, n); err != nil {
			return Rule{}, err
		}
	}
	statusText, _ := leafText(node.childrenNamed("Status"))
	status, err := checkStatus(statusText, n)
	if err != nil {
		return Rule{}, err
	}
	days, newer, err := parseS3Expiration(expiration, n)
	if err != nil {
		return Rule{}, err
	}
	if err := checkS3Filter(filter, n); err != nil {
		return Rule{}, err
	}
	return Rule{ID: id, Status: status, NoncurrentDays: days, NewerNoncurrentVersions: newer}, nil
}

func parseS3Expiration(nodes []*xmlNode, n int) (int64, int64, error) {
	if len(nodes) != 1 || !nodes[0].isObject() {
		return 0, 0, malformed("Rule %d NoncurrentVersionExpiration must be an object", n)
	}
	node := nodes[0]
	if k, ok := node.unknownKey("NoncurrentDays", "NewerNoncurrentVersions"); ok {
		return 0, 0, malformed("Rule %d expiration contains unsupported field %s", n, k)
	}
	daysNodes := node.childrenNamed("NoncurrentDays")
	if len(daysNodes) == 0 {
		return 0, 0, malformed("Rule %d NoncurrentVersionExpiration must contain NoncurrentDays", n)
	}
	days, ok := parseS3Integer(daysNodes)
	if !ok {
		return 0, 0, invalidArgument(msgInvalidNoncurrentDays)
	}
	var newer *int64
	if newerNodes := node.childrenNamed("NewerNoncurrentVersions"); len(newerNodes) > 0 {
		v, ok := parseS3Integer(newerNodes)
		if !ok {
			return 0, 0, invalidArgument(msgInvalidNewerVersions)
		}
		newer = &v
	}
	return checkExpiration(days, newer)
}

// parseS3Integer parses a non-negative decimal integer, ignoring surrounding
// whitespace.
func parseS3Integer(nodes []*xmlNode) (int64, bool) {
	text, ok := leafText(nodes)
	if !ok {
		return 0, false
	}
	digits := strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
	if digits == "" || strings.TrimLeft(digits, "0123456789") != "" {
		return 0, false
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || v > maxSafeInteger {
		return 0, false
	}
	return v, true
}

// checkS3Filter accepts only the whole-bucket filter: an empty Filter element
// or one holding just an empty Prefix.
func checkS3Filter(nodes []*xmlNode, n int) error {
	if text, ok := leafText(nodes); ok {
		if text == "" {
			return nil
		}
		return malformed("Rule %d Filter must be an object", n)
	}
	if len(nodes) != 1 {
		return malformed("Rule %d Filter must be an object", n)
	}
	keys := nodes[0].keys()
	if len(keys) == 1 && keys[0] == "Prefix" {
		if text, ok := leafText(nodes[0].childrenNamed("Prefix")); ok && text == "" {
			return nil
		}
	}
	msg := fmt.Sprintf("Rule %d uses a lifecycle filter that is not supported in v1", n)
	if len(keys) == 1 && slices.Contains(s3FilterElements, keys[0]) {
		return invalidRequest("%s", msg)
	}
	return malformed("%s", msg)
}

// checkNamespace allows only an xmlns attribute naming the S3 namespace.
func checkNamespace(node *xmlNode, label string) error {
	if len(node.attrs) == 0 {
		return nil
	}
	for _, a := range node.attrs {
		if name := qualifiedName(a.Name); name != "xmlns" {
			return malformed("%s attributes contains unsupported field %s", label, name)
		}
	}
	if node.attrs[len(node.attrs)-1].Value != S3Namespace {
		return malformed("%s has an invalid XML namespace", label)
	}
	return nil
}

// MarshalS3 encodes a configuration as a GetBucketLifecycleConfiguration
// document. ParseS3 reads it back to the same configuration.
func MarshalS3(c Configuration) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header[:len(xml.Header)-1])
	b.WriteString(`<LifecycleConfiguration xmlns="` + S3Namespace + `">`)
	for _, r := range c.Rules {
		b.WriteString("<Rule>")
		if r.ID != "" {
			b.WriteString("<ID>")
			_ = xml.EscapeText(&b, []byte(r.ID))
			b.WriteString("</ID>")
		}
		b.WriteString("<Status>" + string(r.Status) + "</Status><Filter/><NoncurrentVersionExpiration>")
		b.WriteString("<NoncurrentDays>" + strconv.FormatInt(r.NoncurrentDays, 10) + "</NoncurrentDays>")
		if r.NewerNoncurrentVersions != 0 {
			b.WriteString("<NewerNoncurrentVersions>" + strconv.FormatInt(r.NewerNoncurrentVersions, 10) + "</NewerNoncurrentVersions>")
		}
		b.WriteString("</NoncurrentVersionExpiration></Rule>")
	}
	b.WriteString("</LifecycleConfiguration>")
	return b.Bytes()
}

// xmlNode is an element of a parsed document. Its shape follows the object
// model S3 bodies are validated against: an element with neither child
// elements nor attributes is a string (its text); any other element is an
// object whose keys are its child element names, "$" for its attributes and
// "_" for text that is not whitespace.
type xmlNode struct {
	name     string
	attrs    []xml.Attr
	children []*xmlNode
	text     strings.Builder
}

func (n *xmlNode) isObject() bool { return len(n.children) > 0 || len(n.attrs) > 0 }

func (n *xmlNode) keys() []string {
	var keys []string
	for _, c := range n.children {
		if !slices.Contains(keys, c.name) {
			keys = append(keys, c.name)
		}
	}
	if len(n.attrs) > 0 {
		keys = append(keys, "$")
	}
	if strings.TrimSpace(n.text.String()) != "" {
		keys = append(keys, "_")
	}
	return keys
}

func (n *xmlNode) unknownKeys(allowed ...string) []string {
	var unknown []string
	for _, k := range n.keys() {
		if !slices.Contains(allowed, k) {
			unknown = append(unknown, k)
		}
	}
	return unknown
}

func (n *xmlNode) unknownKey(allowed ...string) (string, bool) {
	if unknown := n.unknownKeys(allowed...); len(unknown) > 0 {
		return unknown[0], true
	}
	return "", false
}

func (n *xmlNode) childrenNamed(name string) []*xmlNode {
	var out []*xmlNode
	for _, c := range n.children {
		if c.name == name {
			out = append(out, c)
		}
	}
	return out
}

// leafText returns the text of a field given exactly once as a string.
func leafText(nodes []*xmlNode) (string, bool) {
	if len(nodes) != 1 || nodes[0].isObject() {
		return "", false
	}
	return nodes[0].text.String(), true
}

func qualifiedName(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return n.Space + ":" + n.Local
}

// parseXML reads a document with exactly one root element. Names keep their
// prefixes; DOCTYPE declarations are rejected, comments and processing
// instructions ignored, and a leading byte order mark skipped.
func parseXML(r io.Reader) (*xmlNode, error) {
	br := bufio.NewReader(r)
	if bom, err := br.Peek(3); err == nil && bytes.Equal(bom, []byte("\xEF\xBB\xBF")) {
		_, _ = br.Discard(3)
	}
	d := xml.NewDecoder(br)
	d.Strict = true
	var (
		root  *xmlNode
		stack []*xmlNode
	)
	for {
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			node := &xmlNode{name: qualifiedName(t.Name), attrs: t.Attr}
			switch {
			case len(stack) > 0:
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			case root == nil:
				root = node
			default:
				return nil, errors.New("XML payload must contain a single root element")
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1].name != qualifiedName(t.Name) {
				return nil, fmt.Errorf("unexpected end element </%s>", qualifiedName(t.Name))
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			} else if len(bytes.TrimSpace(t)) > 0 {
				return nil, errors.New("XML payload must contain a single root element")
			}
		case xml.Directive:
			return nil, errors.New("DOCTYPE is not supported")
		}
		if len(stack) > math.MaxInt16 {
			return nil, errors.New("XML payload is nested too deeply")
		}
	}
	if root == nil || len(stack) > 0 {
		return nil, errors.New("XML payload must contain a single root element")
	}
	return root, nil
}
