package config

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"xykcb-server/internal/model"
)

// DriverType identifies which upstream school protocol adapter handles a school.
type DriverType string

const (
	DriverQZNJWHD DriverType = "qznjwhd"
	DriverQZJXSXD DriverType = "qzjsxsd"
)

// SchoolSpec holds declarative configuration for one supported university.
type SchoolSpec struct {
	ID                 string
	Name               map[string]string
	Driver             DriverType
	BaseURL            string
	LoginType          string
	RequiresCaptcha    bool
	EncodedLogin       bool
	CaptchaPath        string
	LoginPath          string
	SchedulePath       string
	CalendarPath       string
	TextbookPathPrefix string
	ScheduleTableID    string
	DefaultSunday0     bool
	TermPattern        string
	Capabilities       []string
	DefaultWeeks       int
	TimeSlots          []model.TimeSlot

	capSet            map[string]struct{}
	mergeableSections []string
	termRegex         *regexp.Regexp
}

var registry = map[string]SchoolSpec{
	"hnit": {
		ID: "hnit",
		Name: map[string]string{
			"zh-cn": "湖南工学院",
			"en":    "Hunan Institute of Technology",
			"fr":    "Institut de technologie du Hunan",
			"ru":    "Хунаньский технологический институт",
			"es":    "Instituto de Tecnología de Hunan",
			"ar":    "معهد هونان للتكنولوجيا",
		},
		Driver:          DriverQZNJWHD,
		BaseURL:         "https://jw.hnit.edu.cn/njwhd",
		LoginType:       "password",
		RequiresCaptcha: false,
		Capabilities: []string{
			"profile",
			"terms",
			"schedule",
			"grades",
			"social_grades",
			"exams",
			"training_plan",
			"teaching_progress",
			"academic_warnings",
			"textbooks",
			"classrooms",
		},
		DefaultWeeks: 20,
		TimeSlots: []model.TimeSlot{
			{Section: 1, Start: "08:30", End: "09:15", PeriodGroup: 1},
			{Section: 2, Start: "09:20", End: "10:05", PeriodGroup: 1},
			{Section: 3, Start: "10:25", End: "11:10", PeriodGroup: 2},
			{Section: 4, Start: "11:15", End: "12:00", PeriodGroup: 2},
			{Section: 5, Start: "14:00", End: "14:45", PeriodGroup: 3},
			{Section: 6, Start: "14:50", End: "15:35", PeriodGroup: 3},
			{Section: 7, Start: "15:55", End: "16:40", PeriodGroup: 4},
			{Section: 8, Start: "16:45", End: "17:30", PeriodGroup: 4},
			{Section: 9, Start: "19:00", End: "19:45", PeriodGroup: 5},
			{Section: 10, Start: "19:50", End: "20:35", PeriodGroup: 5},
		},
	},
	"hynu": {
		ID: "hynu",
		Name: map[string]string{
			"zh-cn": "衡阳师范学院",
			"en":    "Hengyang Normal University",
			"fr":    "Université normale de Hengyang",
			"ru":    "Хэнъянский педагогический университет",
			"es":    "Universidad Normal de Hengyang",
			"ar":    "جامعة هنغيانغ للمعلمين",
		},
		Driver:             DriverQZJXSXD,
		BaseURL:            "https://hysfjw.hynu.edu.cn",
		LoginType:          "password",
		RequiresCaptcha:    false,
		EncodedLogin:       true,
		LoginPath:          "/Logon.do?method=logon",
		SchedulePath:       "/jsxsd/xskb/xskb_list.do",
		CalendarPath:       "/jsxsd/jxzl/jxzl_query",
		TextbookPathPrefix: "/jsxsd/nxsjc",
		ScheduleTableID:    "timetable",
		DefaultSunday0:     false,
		TermPattern:        `^[0-9]{4}-[0-9]{4}-[12]$`,
		Capabilities: []string{
			"profile",
			"terms",
			"schedule",
			"grades",
			"social_grades",
			"exams",
			"training_plan",
			"teaching_progress",
			"academic_warnings",
			"textbooks",
			"classrooms",
		},
		DefaultWeeks: 20,
		TimeSlots: []model.TimeSlot{
			{Section: 1, Start: "08:30", End: "09:15", PeriodGroup: 1},
			{Section: 2, Start: "09:25", End: "10:10", PeriodGroup: 1},
			{Section: 3, Start: "10:30", End: "11:15", PeriodGroup: 2},
			{Section: 4, Start: "11:25", End: "12:10", PeriodGroup: 2},
			{Section: 5, Start: "14:30", End: "15:15", PeriodGroup: 3},
			{Section: 6, Start: "15:25", End: "16:10", PeriodGroup: 3},
			{Section: 7, Start: "16:30", End: "17:15", PeriodGroup: 4},
			{Section: 8, Start: "17:25", End: "18:10", PeriodGroup: 4},
			{Section: 9, Start: "19:30", End: "20:15", PeriodGroup: 5},
			{Section: 10, Start: "20:25", End: "21:10", PeriodGroup: 5},
			{Section: 11, Start: "21:20", End: "22:05", PeriodGroup: 6},
			{Section: 12, Start: "22:15", End: "23:00", PeriodGroup: 6},
		},
	},
	"usc": {
		ID: "usc",
		Name: map[string]string{
			"zh-cn": "南华大学",
			"en":    "University of South China",
			"fr":    "Université de Chine du Sud",
			"ru":    "Университет Южного Китая",
			"es":    "Universidad del Sur de China",
			"ar":    "جامعة جنوب الصين",
		},
		Driver:             DriverQZJXSXD,
		BaseURL:            "http://jwzx.usc.edu.cn:8924",
		LoginType:          "password_captcha",
		RequiresCaptcha:    true,
		EncodedLogin:       false,
		CaptchaPath:        "/verifycode.servlet",
		LoginPath:          "/Logon.do?method=logon",
		SchedulePath:       "/jsxsd/xskb/xskb_list.do",
		CalendarPath:       "/jsxsd/jxzl/jxzl_query",
		TextbookPathPrefix: "/jsxsd/nxsjcByNhdx",
		ScheduleTableID:    "kbtable",
		DefaultSunday0:     true,
		TermPattern:        `^[0-9]{4}-[0-9]{4}-[123]$`,
		Capabilities: []string{
			"profile",
			"terms",
			"schedule",
			"grades",
			"social_grades",
			"exams",
			"training_plan",
			"teaching_progress",
			"academic_warnings",
			"textbooks",
			"classrooms",
		},
		DefaultWeeks: 20,
		TimeSlots: []model.TimeSlot{
			{Section: 1, Start: "08:00", End: "08:45", PeriodGroup: 1},
			{Section: 2, Start: "08:55", End: "09:40", PeriodGroup: 1},
			{Section: 3, Start: "10:00", End: "10:45", PeriodGroup: 2},
			{Section: 4, Start: "10:55", End: "11:40", PeriodGroup: 2},
			{Section: 5, Start: "15:00", End: "15:45", PeriodGroup: 3},
			{Section: 6, Start: "15:55", End: "16:40", PeriodGroup: 3},
			{Section: 7, Start: "17:00", End: "17:45", PeriodGroup: 4},
			{Section: 8, Start: "17:55", End: "18:40", PeriodGroup: 4},
			{Section: 9, Start: "20:00", End: "20:45", PeriodGroup: 5},
			{Section: 10, Start: "20:55", End: "21:40", PeriodGroup: 5},
		},
	},
}

var schoolOrder = []string{"hnit", "hynu", "usc"}

func init() {
	for id, spec := range registry {
		caps := make(map[string]struct{}, len(spec.Capabilities))
		for _, c := range spec.Capabilities {
			caps[c] = struct{}{}
		}
		spec.capSet = caps
		spec.mergeableSections = MergeableSections(spec.TimeSlots)
		if spec.TermPattern != "" {
			if re, err := regexp.Compile(spec.TermPattern); err == nil {
				spec.termRegex = re
			}
		}
		registry[id] = spec
	}
}

// HasCapability reports whether the school supports the named capability.
func (s SchoolSpec) HasCapability(capability string) bool {
	if s.capSet != nil {
		_, ok := s.capSet[capability]
		return ok
	}
	for _, c := range s.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// PrecomputedMergeableSections returns a fresh slice of contiguous period groups for the school.
func (s SchoolSpec) PrecomputedMergeableSections() []string {
	if s.mergeableSections != nil {
		return append([]string(nil), s.mergeableSections...)
	}
	return MergeableSections(s.TimeSlots)
}

// TermRegex returns the precompiled term ID regular expression, or nil if none is configured.
func (s SchoolSpec) TermRegex() *regexp.Regexp {
	if s.termRegex != nil {
		return s.termRegex
	}
	if s.TermPattern != "" {
		if re, err := regexp.Compile(s.TermPattern); err == nil {
			return re
		}
	}
	return nil
}

// WeekStartDay returns 7 when the school defaults to Sunday-first weeks, or 0 for Monday-first.
func (s SchoolSpec) WeekStartDay() int {
	if s.DefaultSunday0 {
		return 7
	}
	return 0
}

// Lookup returns a school specification by canonical ID.
func Lookup(id string) (SchoolSpec, bool) {
	spec, ok := registry[strings.ToLower(strings.TrimSpace(id))]
	return spec, ok
}

// ListSummaries returns public metadata for all configured schools in stable order.
func ListSummaries() []model.SchoolSummary {
	out := make([]model.SchoolSummary, 0, len(schoolOrder))
	for _, id := range schoolOrder {
		spec := registry[id]
		caps := append([]string(nil), spec.Capabilities...)
		names := make(map[string]string, len(spec.Name))
		for k, v := range spec.Name {
			names[k] = v
		}
		out = append(out, model.SchoolSummary{
			ID:              spec.ID,
			Name:            names,
			LoginType:       spec.LoginType,
			RequiresCaptcha: spec.RequiresCaptcha,
			Capabilities:    caps,
			WeekStartDay:    spec.WeekStartDay(),
		})
	}
	return out
}

// MergeableSections computes contiguous section ranges (e.g. "1-2") from PeriodGroup.
func MergeableSections(slots []model.TimeSlot) []string {
	groups := map[int][]int{}
	keys := []int{}
	for _, slot := range slots {
		if slot.PeriodGroup <= 0 {
			continue
		}
		if _, ok := groups[slot.PeriodGroup]; !ok {
			keys = append(keys, slot.PeriodGroup)
		}
		groups[slot.PeriodGroup] = append(groups[slot.PeriodGroup], slot.Section)
	}
	sort.Ints(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		secs := append([]int(nil), groups[k]...)
		sort.Ints(secs)
		if len(secs) >= 2 {
			out = append(out, fmt.Sprintf("%d-%d", secs[0], secs[len(secs)-1]))
		}
	}
	return out
}

// SemesterSortKey converts "YYYY-YYYY-N" into a comparable integer.
func SemesterSortKey(termID string) int {
	s := strings.ReplaceAll(strings.TrimSpace(termID), "-", "")
	n, _ := strconv.Atoi(s)
	return n
}
