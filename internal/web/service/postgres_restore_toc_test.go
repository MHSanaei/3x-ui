package service

import (
	"strings"
	"testing"
)

func TestFilterPostgresRestoreTOCListDropsMaintenanceExtensions(t *testing.T) {
	list := strings.Join([]string{
		";",
		"; Archive created at 2026-12-23 12:00:00 UTC",
		";     dbname: xui",
		";",
		"3; 3079 16396 EXTENSION - pg_repack panel",
		"3528; 0 0 COMMENT - EXTENSION pg_repack ",
		"2; 3079 16386 EXTENSION - pgstattuple panel",
		"3529; 0 0 COMMENT - EXTENSION pgstattuple ",
		"225; 1259 16435 TABLE public clients panel",
		"3521; 0 16435 TABLE DATA public clients panel",
		"3370; 2606 16444 CONSTRAINT public clients clients_pkey panel",
		"999; 1259 16435 TABLE public other_extension_like panel",
		"",
	}, "\r\n")
	filtered := string(filterPostgresRestoreTOCList([]byte(list)))
	for _, unwanted := range []string{"pg_repack", "pgstattuple"} {
		if strings.Contains(filtered, unwanted) {
			t.Fatalf("filtered TOC still contains %q:\n%s", unwanted, filtered)
		}
	}
	for _, kept := range []string{"TABLE public clients", "TABLE DATA public clients", "TABLE public other_extension_like", "; Archive created"} {
		if !strings.Contains(filtered, kept) {
			t.Fatalf("filtered TOC dropped %q:\n%s", kept, filtered)
		}
	}
	if strings.Contains(filtered, "\r") {
		t.Fatalf("filtered TOC retained carriage returns: %q", filtered)
	}
}
