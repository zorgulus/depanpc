package main

import (
	"strings"
	"testing"
	"time"
)

const goodKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJRNuJKL5igEWpysABrHEOgqoQ/nYk4vijNLZsZfwfXS"

func TestValidatePubKey(t *testing.T) {
	if _, err := validatePubKey(goodKey + " commentaire"); err != nil {
		t.Fatalf("clé valide refusée: %v", err)
	}
	bad := []string{
		"", "ssh-rsa AAAAB3Nza", "command=\"rm -rf /\" " + goodKey,
		goodKey + "\nssh-ed25519 AAAA", "ssh-ed25519 AAAA", "ssh-ed25519 ../../etc AAAA",
	}
	for _, b := range bad {
		if k, err := validatePubKey(b); err == nil && k != goodKey {
			t.Errorf("clé douteuse acceptée: %q -> %q", b, k)
		}
	}
	// une option devant la clé ne doit jamais passer
	if _, err := validatePubKey("restrict " + goodKey); err == nil {
		t.Error("option devant la clé acceptée")
	}
}

func TestBuildKeyLine(t *testing.T) {
	l := buildKeyLine(goodKey, time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC))
	if !strings.HasPrefix(l, "restrict,pty ssh-ed25519 ") || !isOurLine(l) || !strings.Contains(l, "expires=20261217T220000Z") {
		t.Fatalf("ligne inattendue: %q", l)
	}
}

func TestAddRemoveRestoresOriginal(t *testing.T) {
	line := buildKeyLine(goodKey, time.Now())
	for _, orig := range []string{
		"", "ssh-ed25519 AAAAorig audit@lan\r\n",
		"ssh-ed25519 AAAAone a\r\nssh-ed25519 AAAAtwo b\r\n",
		"ssh-ed25519 AAAAnoeol a",
	} {
		added := addKeyLine(orig, line)
		if strings.Count(added, sshMarker) != 1 {
			t.Fatalf("marqueur attendu 1 fois: %q", added)
		}
		// idempotent
		if addKeyLine(added, line) != added {
			t.Fatalf("addKeyLine non idempotent pour %q", orig)
		}
		back, n := removeKeyLines(added)
		if n != 1 {
			t.Fatalf("n=%d attendu 1", n)
		}
		want := strings.TrimRight(orig, "\r\n")
		if want != "" {
			want += "\r\n"
		}
		if back != want {
			t.Fatalf("restauration différente:\n got=%q\nwant=%q", back, want)
		}
	}
}

func TestRemoveLeavesForeignKeys(t *testing.T) {
	c := "ssh-ed25519 AAAAx nicolas-tailnet-shared-key\r\nssh-ed25519 AAAAy audit@192.168.1.231\r\n"
	got, n := removeKeyLines(c)
	if n != 0 || got != c {
		t.Fatalf("a modifié des clés étrangères: n=%d %q", n, got)
	}
}

func TestPsEncodeRoundtripLength(t *testing.T) {
	if psEncode("a") != "YQA=" {
		t.Fatalf("encodage UTF-16LE inattendu: %s", psEncode("a"))
	}
}

func TestSanitizeStartType(t *testing.T) {
	for in, want := range map[string]string{"Automatic": "Automatic", "Disabled": "Disabled", "x; calc": "Manual", "": "Manual"} {
		if sanitizeStartType(in) != want {
			t.Errorf("%q -> %q", in, sanitizeStartType(in))
		}
	}
}
