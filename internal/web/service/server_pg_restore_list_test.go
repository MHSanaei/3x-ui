package service

import (
	"strings"
	"testing"
)

func TestFilterPgRestoreListRemovesHostExtensions(t *testing.T) {
	input := `;
; Archive created at 2026-12-23 03:00:00 UTC
;
; Selected TOC Entries:
;
2; 3079 505291 EXTENSION - pg_repack
3542; 0 0 COMMENT - EXTENSION pg_repack
3; 3079 505329 EXTENSION - pgstattuple
3543; 0 0 COMMENT - EXTENSION pgstattuple
4; 3079 505330 EXTENSION - hstore
3544; 0 0 COMMENT - EXTENSION hstore
225; 1259 505340 TABLE public clients xui
3533; 0 505340 TABLE DATA public clients xui
3376; 2606 505351 CONSTRAINT public clients clients_email_key xui
`
	filtered, err := filterPgRestoreList([]byte(input), map[string]restoreExtension{"pg_repack": {Compatible: true}, "pgstattuple": {Compatible: true}, "hstore": {Owned: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filterPgRestoreList([]byte(input), map[string]restoreExtension{"pg_repack": {Compatible: true}, "pgstattuple": {Compatible: true}}); err == nil {
		t.Fatal("accepted a restore with missing hstore")
	}
	if _, err := filterPgRestoreList([]byte(input), map[string]restoreExtension{
		"pg_repack": {}, "pgstattuple": {Compatible: true}, "hstore": {Owned: true},
	}); err == nil {
		t.Fatal("accepted a restore with incompatible extension membership")
	}
	got := string(filtered)
	for _, forbidden := range []string{"pg_repack", "pgstattuple"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("filtered TOC kept %q:\n%s", forbidden, got)
		}
	}
	for _, required := range []string{
		"; Selected TOC Entries:",
		"EXTENSION - hstore",
		"COMMENT - EXTENSION hstore",
		"225; 1259 505340 TABLE public clients xui",
		"3533; 0 505340 TABLE DATA public clients xui",
		"3376; 2606 505351 CONSTRAINT public clients clients_email_key xui",
	} {
		if !strings.Contains(got, required) {
			t.Fatalf("filtered TOC dropped %q:\n%s", required, got)
		}
	}
}
