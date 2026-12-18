package wa

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	waStore "go.mau.fi/whatsmeow/store"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// applyWAVersionOverride lets WACLI_WA_VERSION replace the built-in web client version when WhatsApp rejects it (405).
func applyWAVersionOverride(log waLog.Logger) {
	raw := strings.TrimSpace(os.Getenv("WACLI_WA_VERSION"))
	if raw == "" {
		return
	}
	v, err := parseWAVersion(raw)
	if err != nil {
		log.Warnf("Ignoring WACLI_WA_VERSION: %v", err)
		return
	}
	log.Warnf("WACLI_WA_VERSION: using WhatsApp web version %s instead of the built-in %s", v, waStore.GetWAVersion())
	waStore.SetWAVersion(v)
}

func parseWAVersion(s string) (waStore.WAVersionContainer, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return waStore.WAVersionContainer{}, fmt.Errorf("%q is not three dot-separated numbers", s)
	}
	var v waStore.WAVersionContainer
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return waStore.WAVersionContainer{}, fmt.Errorf("%q is not three dot-separated numbers", s)
		}
		v[i] = uint32(n)
	}
	if v.IsZero() {
		return waStore.WAVersionContainer{}, fmt.Errorf("%q is all zeros", s)
	}
	return v, nil
}
