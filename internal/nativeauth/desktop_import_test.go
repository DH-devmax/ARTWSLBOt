package nativeauth

import "testing"

func TestDesktopImportPolicy(t *testing.T) {
	legacy := Deployment{ProtocolVersion: "2.8.3", Origin: "https://previous.invalid", Metadata: []uint64{1}}
	relabel := legacy
	relabel.ProtocolVersion = "2.8.5"
	current := relabel
	current.Origin = "https://new.invalid"
	for _, tc := range []struct {
		name                string
		previous            *Deployment
		next                Deployment
		preserve, unchanged bool
		code                string
	}{
		{"current install", nil, current, true, false, ""},
		{"old install", nil, legacy, true, false, "native_desktop_import_version"},
		{"legacy no-op", &legacy, legacy, true, false, "native_desktop_import_version"},
		{"legacy rewrite", &legacy, legacy, false, false, "native_desktop_import_version"},
		{"rename", &legacy, relabel, true, false, "native_desktop_version_only"},
		{"force rename", &legacy, relabel, false, false, "native_desktop_version_only"},
		{"upgrade", &legacy, current, true, false, ""},
		{"downgrade", &current, legacy, false, false, "native_desktop_import_version"},
		{"preserve", &current, current, true, true, ""},
		{"explicit replacement", &current, current, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unchanged, err := CheckDesktopImport(tc.previous, tc.next, tc.preserve)
			if unchanged != tc.unchanged || (err == nil) != (tc.code == "") || err != nil && err.Error() != tc.code {
				t.Fatalf("unchanged=%v err=%v", unchanged, err)
			}
		})
	}
	if legacy.ProtocolVersion != "2.8.3" || DesktopSessionCompatible("2.8.3", "2.8.5") || DesktopSessionCompatible("2.8.5", "2.8.3") {
		t.Fatal("version mismatch accepted or prior deployment mutated")
	}
}
