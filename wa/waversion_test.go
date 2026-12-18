package wa

import (
	"testing"

	waStore "go.mau.fi/whatsmeow/store"
)

func TestParseWAVersion(t *testing.T) {
	valid := map[string]waStore.WAVersionContainer{
		"2.3000.1059353698":     {2, 3000, 1059353698},
		"  2.3000.1043636855\n": {2, 3000, 1043636855},
		"2.3000.4294967295":     {2, 3000, 4294967295},
	}
	for in, want := range valid {
		got, err := parseWAVersion(in)
		if err != nil || got != want {
			t.Errorf("parseWAVersion(%q) = %v, %v; want %v", in, got, err, want)
		}
	}

	for _, in := range []string{
		"",
		"2.3000",
		"2.3000.1.4",
		"2.3000.abc",
		"v2.3000.1059353698",
		"2.3000.-1",
		"2.3000.+5",
		"2..1059353698",
		"2.3000.4294967296",
		"0.0.0",
	} {
		if got, err := parseWAVersion(in); err == nil {
			t.Errorf("parseWAVersion(%q) = %v; want an error", in, got)
		}
	}
}
