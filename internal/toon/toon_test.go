// SPDX-License-Identifier: AGPL-3.0-or-later

package toon

import (
	"strings"
	"testing"
)

func TestEncodeTabularAndPassthrough(t *testing.T) {
	raw := `[{"id":1,"name":"alpha"},{"id":2,"name":"beta"}]`
	got := MaybeEncodeJSON(raw, true)
	if !strings.Contains(got, "[2]{id,name}:") || !strings.Contains(got, "1,alpha") {
		t.Fatalf("unexpected TOON:\n%s", got)
	}
	if MaybeEncodeJSON(raw, false) != raw {
		t.Fatal("disabled TOON should return raw JSON")
	}
	if MaybeEncodeJSON("plain text", true) != "plain text" {
		t.Fatal("non-JSON should pass through unchanged")
	}
}
