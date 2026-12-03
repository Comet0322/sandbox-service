package secret

import (
	"strings"
	"testing"
)

func keys(t *testing.T) *Keys {
	k, err := New([]byte(strings.Repeat("m", 32)), []byte(strings.Repeat("p", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRoute(t *testing.T) {
	k := keys(t)
	tok := k.Route("oma", "sbx1", 44772)
	c, s, p, err := k.ParseRoute(tok)
	if err != nil || c != "oma" || s != "sbx1" || p != 44772 {
		t.Fatalf("%v %s %s %d", err, c, s, p)
	}
	other, _ := New([]byte(strings.Repeat("x", 32)), []byte(strings.Repeat("p", 32)))
	if _, _, _, err := other.ParseRoute(tok); err == nil {
		t.Fatal("a token of another master verified")
	}
	enc, mac, _ := strings.Cut(tok, ".")
	forged := enc[:len(enc)-2] + "AA." + mac
	if _, _, _, err := k.ParseRoute(forged); err == nil {
		t.Fatal("a forged token verified")
	}
}

func TestDerivationsDiffer(t *testing.T) {
	k := keys(t)
	if k.Execd("s", 1) == k.Execd("s", 2) || k.Bootstrap("p") == k.Credential("p") {
		t.Fatal("derivations collide")
	}
	if k.BootstrapVerifier("p") != Hash(k.Bootstrap("p")) || !strings.HasPrefix(Hash("x"), "sha256:") {
		t.Fatal("verifier")
	}
}

func TestSeal(t *testing.T) {
	k := keys(t)
	sealed, err := k.Seal([]byte(`{"A":"1"}`), "sbx1")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := k.Open(sealed, "sbx1"); err != nil || string(out) != `{"A":"1"}` {
		t.Fatal(err)
	}
	if _, err := k.Open(sealed, "sbx2"); err == nil {
		t.Fatal("opened with another sandbox's AAD")
	}
}
