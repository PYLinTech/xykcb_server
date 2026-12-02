package qznjwhd

import (
	"testing"

	"xykcb-server/internal/model"
)

func TestOccupiedSectionsOverlap(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		occupied string
		weekday  int
		start    int
		end      int
		want     bool
	}{
		{"empty", "", 2, 1, 2, false},
		{"other sections same day 1-2", "203,204,205,206", 2, 1, 2, false},
		{"other sections same day 3-10", "201,202", 2, 3, 10, false},
		{"middle overlap 3-4", "201,202,203,204,205,206,207,208", 2, 3, 4, true},
		{"middle overlap 5-6", "201,202,203,204,205,206,207,208", 2, 5, 6, true},
		{"middle overlap 2-5", "201,202,203,204,205,206,207,208", 2, 2, 5, true},
		{"single section overlap 3-3", "201,202,203,204", 2, 3, 3, true},
		{"overlap 7-8", "203,204,205,206,207,208,209,210", 2, 7, 8, true},
		{"other weekday ignored", "301,302", 2, 1, 2, false},
		{"sunday weekday 7 overlap", "701,702", 7, 1, 2, true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := occupiedSectionsOverlap(tc.occupied, tc.weekday, tc.start, tc.end)
			if got != tc.want {
				t.Fatalf("occupiedSectionsOverlap(%q, %d, %d, %d) = %v, want %v", tc.occupied, tc.weekday, tc.start, tc.end, got, tc.want)
			}
		})
	}
}

func TestFilterIdleClassrooms(t *testing.T) {
	t.Parallel()

	raw := []model.IdleClassroomItem{
		{Name: "1112-2（实验室）", OccupiedSections: ""},
		{Name: "1406（智慧教室）", OccupiedSections: "203,204,205,206"},
		{Name: "1511(多媒体)", OccupiedSections: "201,202"},
		{Name: "1612（一般教室）", OccupiedSections: "201,202,203,204,205,206,207,208"},
		{Name: "5108（实验室）", OccupiedSections: "203,204,205,206,207,208,209,210"},
		{Name: "(已停用)1201（一般教室）", OccupiedSections: ""},
		{Name: "（停用）2301", OccupiedSections: ""},
		{Name: "周三占课101", OccupiedSections: "301,302"},
	}

	t.Run("tuesday 3-4 preserves non-conflicting names including disabled label and excludes overlaps", func(t *testing.T) {
		got := filterIdleClassrooms(raw, "2026-12-01", "03", "04")
		wantNames := []string{
			"1112-2（实验室）",
			"1511(多媒体)",
			"(已停用)1201（一般教室）",
			"（停用）2301",
			"周三占课101",
		}
		if len(got) != len(wantNames) {
			t.Fatalf("got %d rooms (%+v), want %v", len(got), got, wantNames)
		}
		for i, want := range wantNames {
			if got[i].Name != want {
				t.Fatalf("got[%d].Name = %q, want %q", i, got[i].Name, want)
			}
		}
	})

	t.Run("tuesday 1-2 keeps non-overlapping and preserves disabled label", func(t *testing.T) {
		got := filterIdleClassrooms(raw, "2026-12-01", "1", "2")
		wantNames := []string{
			"1112-2（实验室）",
			"1406（智慧教室）",
			"5108（实验室）",
			"(已停用)1201（一般教室）",
			"（停用）2301",
			"周三占课101",
		}
		if len(got) != len(wantNames) {
			t.Fatalf("got %d rooms (%+v), want %v", len(got), got, wantNames)
		}
		for i, want := range wantNames {
			if got[i].Name != want {
				t.Fatalf("got[%d].Name = %q, want %q", i, got[i].Name, want)
			}
		}
	})

	t.Run("sunday resolves weekday 7", func(t *testing.T) {
		sunItems := []model.IdleClassroomItem{
			{Name: "周日占课", OccupiedSections: "701,702"},
			{Name: "周日空闲", OccupiedSections: "201,202"},
		}
		got := filterIdleClassrooms(sunItems, "2026-12-06", "1", "2")
		if len(got) != 1 || got[0].Name != "周日空闲" {
			t.Fatalf("got %+v, want [周日空闲]", got)
		}
	})

	t.Run("all conflicting returns non-nil empty slice", func(t *testing.T) {
		got := filterIdleClassrooms([]model.IdleClassroomItem{
			{Name: "1612（一般教室）", OccupiedSections: "203,204"},
			{Name: "5108（实验室）", OccupiedSections: "204,205"},
		}, "2026-12-01", "3", "4")
		if got == nil || len(got) != 0 {
			t.Fatalf("expected non-nil empty slice, got %#v", got)
		}
	})
}
