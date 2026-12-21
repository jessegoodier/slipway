package sealed

import (
	"bytes"
	"strings"
	"testing"
)

func box(t *testing.T, keys ...string) *Box {
	t.Helper()
	b, err := New(strings.Join(keys, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealOpen(t *testing.T) {
	b := box(t, NewKey("k1"))
	v := b.Seal("bob-api-key", "jane", []byte("secret"))
	if bytes.Contains(v, []byte("secret")) {
		t.Fatal("sealed value contains the plaintext")
	}
	if bytes.Equal(v, b.Seal("bob-api-key", "jane", []byte("secret"))) {
		t.Error("two seals of one value are equal")
	}
	if pt, err := b.Open("bob-api-key", "jane", v); err != nil || string(pt) != "secret" {
		t.Fatalf("Open = %q, %v", pt, err)
	}
	// A value only opens as what it was sealed as.
	flipped := bytes.Clone(v)
	flipped[len(flipped)-1] ^= 1
	for name, c := range map[string]struct {
		purpose, subject string
		value            []byte
	}{
		"another user":         {"bob-api-key", "joe", v},
		"another purpose":      {"kiro-api-key", "jane", v},
		"purpose and user mix": {"bob-api-ke", "yjane", v},
		"changed":              {"bob-api-key", "jane", flipped},
		"cut short":            {"bob-api-key", "jane", v[:6]},
		"empty":                {"bob-api-key", "jane", nil},
		"unknown version":      {"bob-api-key", "jane", append([]byte{9}, v[1:]...)},
	} {
		if _, err := b.Open(c.purpose, c.subject, c.value); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestRotation(t *testing.T) {
	k1, k2 := NewKey("k1"), NewKey("k2")
	old := box(t, k1).Seal("p", "jane", []byte("x"))
	both := box(t, k2, k1)
	if _, err := both.Open("p", "jane", old); err != nil {
		t.Errorf("an old key no longer opens: %v", err)
	}
	fresh := both.Seal("p", "jane", []byte("x"))
	if _, err := box(t, k2).Open("p", "jane", fresh); err != nil {
		t.Errorf("new values are not sealed with the first key: %v", err)
	}
	if _, err := box(t, k2).Open("p", "jane", old); err == nil || !strings.Contains(err.Error(), `"k1"`) {
		t.Errorf("a missing key should be named: %v", err)
	}
}

func TestBadKeys(t *testing.T) {
	k := NewKey("k1")
	for name, s := range map[string]string{"empty": "", "blank lines": "\n \n", "no id": k[2:], "short": "k1:YWJj",
		"not base64": "k1:***", "repeated id": k + "\n" + NewKey("k1"), "bad id": NewKey("K 1")} {
		if _, err := New(s); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "YWJj") {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}
