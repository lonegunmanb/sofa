package domain

import "testing"

func TestExtractSubject_ApplyPatchMoveCanonicalSubject(t *testing.T) {
	cases := []struct {
		name      string
		args      string
		wantSame  bool
		reference string
	}{
		{
			name:      "hook_patch_text_matches_list_change_move_path",
			args:      `{"input":"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/b.go\n*** End Patch"}`,
			wantSame:  true,
			reference: `[{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}]`,
		},
		{
			name:      "hook_structured_move_matches_map_change_move_path",
			args:      `{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}`,
			wantSame:  true,
			reference: `{"src/a.go":{"type":"update","movePath":"src/b.go"}}`,
		},
		{
			name:      "hook_patch_move_with_different_destination_is_distinct",
			args:      `{"input":"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/c.go\n*** End Patch"}`,
			wantSame:  false,
			reference: `[{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}]`,
		},
	}
	extract := func(args string) SubjectFingerprint {
		return ExtractSubject(CategoryWrite, "apply_patch", []byte(args), nil, "/workspace")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extract(tc.args)
			ref := extract(tc.reference)
			if got.PrimarySubjectKey == "" || ref.PrimarySubjectKey == "" {
				t.Fatalf("empty subject: got=%q ref=%q", got.PrimarySubjectKey, ref.PrimarySubjectKey)
			}
			same := got.PrimarySubjectKey == ref.PrimarySubjectKey
			if same != tc.wantSame {
				t.Fatalf("subject keys equal=%v want %v: got=%q ref=%q",
					same, tc.wantSame, got.PrimarySubjectKey, ref.PrimarySubjectKey)
			}
		})
	}
}
