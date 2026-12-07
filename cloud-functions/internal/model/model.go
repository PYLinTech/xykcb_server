package model

// Response is the canonical JSON envelope returned by all v1 endpoints.
type Response struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// SchoolSummary describes a supported university adapter and its capabilities.
type SchoolSummary struct {
	ID              string            `json:"id"`
	Name            map[string]string `json:"name"`
	LoginType       string            `json:"loginType"`
	RequiresCaptcha bool              `json:"requiresCaptcha"`
	Capabilities    []string          `json:"capabilities"`
	DefaultTimeMode string            `json:"defaultTimeMode,omitempty"`
	WeekStartDay    int               `json:"weekStartDay,omitempty"`
}

// SchoolsResponse wraps the list of supported schools.
type SchoolsResponse struct {
	Schools []SchoolSummary `json:"schools"`
}

// CaptchaChallenge represents an interactive captcha prompt bound to an upstream session.
type CaptchaChallenge struct {
	ChallengeToken string `json:"challengeToken"`
	ImageDataURL   string `json:"imageDataUrl"`
	ExpiresAt      int64  `json:"expiresAt"`
}

// CaptchaInput carries the challenge token and user-entered answer.
type CaptchaInput struct {
	Token string `json:"token"`
	Code  string `json:"code"`
}

// AuthPublicKeyResponse describes the server's RSA-OAEP-256 public key for credential encryption.
type AuthPublicKeyResponse struct {
	KeyID     string `json:"keyId"`
	Algorithm string `json:"algorithm"`
	PublicKey string `json:"publicKey"`
}

// LoginRequest is the JSON payload for POST /api/v1/auth/login.
type LoginRequest struct {
	EncryptedCredential string        `json:"encryptedCredential"`
	Captcha             *CaptchaInput `json:"captcha,omitempty"`
	School              string        `json:"-"`
	Account             string        `json:"-"`
	Password            string        `json:"-"`
	SkipProfile         bool          `json:"-"`
}

// LoginResponse returns an encrypted stateless session token and optional user profile.
type LoginResponse struct {
	SessionToken string       `json:"sessionToken"`
	ExpiresAt    int64        `json:"expiresAt"`
	School       string       `json:"school"`
	Account      string       `json:"account"`
	User         *UserProfile `json:"user,omitempty"`
}

// UserProfile describes basic authenticated student metadata.
type UserProfile struct {
	School    string `json:"school"`
	StudentID string `json:"studentId"`
	Name      string `json:"name,omitempty"`
	Gender    string `json:"gender,omitempty"`
	Academy   string `json:"academy,omitempty"`
	Major     string `json:"major,omitempty"`
	ClassName string `json:"className,omitempty"`
	BirthDate string `json:"birthDate,omitempty"`
}

// TermMeta represents an academic semester option.
type TermMeta struct {
	TermID string `json:"termId"`
	Name   string `json:"name,omitempty"`
}

// TermsResponse returns available terms and the current active term.
type TermsResponse struct {
	CurrentTermID string     `json:"currentTermId"`
	Terms         []TermMeta `json:"terms"`
}

// TimeSlot describes one class period in a semester timetable grid.
type TimeSlot struct {
	Section     int    `json:"section"`
	Start       string `json:"start"`
	End         string `json:"end"`
	PeriodGroup int    `json:"periodGroup"`
}

// TermConfig holds calendar and section timing metadata for a term.
type TermConfig struct {
	TermID            string     `json:"termId"`
	Name              string     `json:"name,omitempty"`
	StartDate         string     `json:"startDate,omitempty"`
	WeekStartDay      int        `json:"weekStartDay,omitempty"`
	CurrentWeek       int        `json:"currentWeek,omitempty"`
	TotalWeeks        int        `json:"totalWeeks"`
	TimeSlots         []TimeSlot `json:"timeSlots"`
	MergeableSections []string   `json:"mergeableSections"`
}

// CourseItem represents one scheduled class meeting entry in a term.
type CourseItem struct {
	ID         string `json:"id"`
	TermID     string `json:"termId"`
	CourseCode string `json:"courseCode,omitempty"`
	PlanID     string `json:"planId,omitempty"`
	Name       string `json:"name"`
	Teacher    string `json:"teacher"`
	Location   string `json:"location"`
	Weekday    int    `json:"weekday"`
	Sections   []int  `json:"sections"`
	Weeks      []int  `json:"weeks"`
	StartTime  string `json:"startTime,omitempty"`
	EndTime    string `json:"endTime,omitempty"`
}

// UnscheduledCourse represents a practice/block course returned outside the weekly grid (nkbList).
type UnscheduledCourse struct {
	TermID     string `json:"termId"`
	CourseCode string `json:"courseCode,omitempty"`
	Name       string `json:"name"`
	Teacher    string `json:"teacher,omitempty"`
	WeeksText  string `json:"weeksText,omitempty"`
	NoticeType string `json:"noticeType,omitempty"`
}

// ScheduleResponse returns semester metadata and normalized course entries.
type ScheduleResponse struct {
	CurrentTermID      string              `json:"currentTermId"`
	ActiveTermID       string              `json:"activeTermId"`
	Terms              []TermConfig        `json:"terms"`
	Available          []TermMeta          `json:"availableTerms"`
	Courses            []CourseItem        `json:"courses"`
	UnscheduledCourses []UnscheduledCourse `json:"unscheduledCourses,omitempty"`
}

// GradeItem represents one normalized course grade entry.
type GradeItem struct {
	CourseCode   string `json:"courseCode"`
	CourseName   string `json:"courseName"`
	TermID       string `json:"termId,omitempty"`
	Credit       string `json:"credit"`
	Score        string `json:"score"`
	GPA          string `json:"gpa"`
	GradeLevel   string `json:"gradeLevel,omitempty"`
	ScoreFlag    string `json:"scoreFlag,omitempty"`
	ExamMethod   string `json:"examMethod,omitempty"`
	ExamNature   string `json:"examNature,omitempty"`
	CourseAttr   string `json:"courseAttr,omitempty"`
	CourseNature string `json:"courseNature,omitempty"`
	PassStatus   string `json:"passStatus,omitempty"`
}

// GradesResponse returns normalized term/overall academic grades.
type GradesResponse struct {
	TermID           string      `json:"termId"`
	Mode             string      `json:"mode"`
	StudentID        string      `json:"studentId"`
	Name             string      `json:"name"`
	AvgGPA           string      `json:"avgGpa"`
	AvgScore         string      `json:"avgScore,omitempty"`
	TotalCredits     string      `json:"totalCredits,omitempty"`
	TotalGradePoints string      `json:"totalGradePoints,omitempty"`
	Terms            []TermMeta  `json:"terms"`
	Items            []GradeItem `json:"items"`
}

// SocialGradeItem represents a social/proficiency test score (e.g. CET-4/6).
type SocialGradeItem struct {
	ID              string `json:"id,omitempty"`
	CourseName      string `json:"courseName"`
	GradeName       string `json:"gradeName,omitempty"`
	ExamDate        string `json:"examDate,omitempty"`
	OverallScore    string `json:"overallScore"`
	WrittenScore    string `json:"writtenScore,omitempty"`
	PracticeScore   string `json:"practiceScore,omitempty"`
	AdmissionTicket string `json:"admissionTicket,omitempty"`
}

// SocialGradesResponse wraps social examination grade entries.
type SocialGradesResponse struct {
	Items []SocialGradeItem `json:"items"`
}

// ExamItem represents one normalized examination arrangement entry.
type ExamItem struct {
	CourseCode string `json:"courseCode"`
	CourseName string `json:"courseName"`
	Location   string `json:"location"`
	Time       string `json:"time"`
}

// ExamsResponse wraps exam arrangement entries.
type ExamsResponse struct {
	TermID string     `json:"termId"`
	Items  []ExamItem `json:"items"`
}

// HourBreakdownItem holds classified teaching hours (e.g. theory vs lab).
type HourBreakdownItem struct {
	Code  string `json:"code,omitempty"`
	Name  string `json:"name"`
	Hours string `json:"hours"`
}

// TrainingPlanItem represents one course entry in the student's training/execution plan.
type TrainingPlanItem struct {
	CourseCode    string              `json:"courseCode"`
	CourseName    string              `json:"courseName"`
	Credit        string              `json:"credit,omitempty"`
	TotalHours    string              `json:"totalHours,omitempty"`
	OpenSemester  string              `json:"openSemester,omitempty"`
	CourseAttr    string              `json:"courseAttr,omitempty"`
	CourseNature  string              `json:"courseNature,omitempty"`
	CourseSystem  string              `json:"courseSystem,omitempty"`
	EvalMethod    string              `json:"evalMethod,omitempty"`
	Department    string              `json:"department,omitempty"`
	WhetherToTest string              `json:"whetherToTest,omitempty"`
	HourBreakdown []HourBreakdownItem `json:"hourBreakdown,omitempty"`
}

// TrainingPlanResponse wraps the student's training or execution plan course entries.
type TrainingPlanResponse struct {
	Source string             `json:"source"`
	TermID string             `json:"termId,omitempty"`
	Items  []TrainingPlanItem `json:"items"`
}

// TeachingProgressItem represents one week entry in the term teaching calendar progress.
type TeachingProgressItem struct {
	Week         string `json:"week"`
	ProgressName string `json:"progressName"`
	IsCurrent    bool   `json:"isCurrent"`
}

// TeachingProgressResponse wraps weekly academic calendar progress.
type TeachingProgressResponse struct {
	TermID string                 `json:"termId"`
	Items  []TeachingProgressItem `json:"items"`
}

// AcademicWarningItem represents a student academic warning record.
type AcademicWarningItem struct {
	ID          string `json:"id,omitempty"`
	TermID      string `json:"termId"`
	MajorName   string `json:"majorName,omitempty"`
	WarningName string `json:"warningName"`
	ResultName  string `json:"resultName,omitempty"`
}

// AcademicWarningsResponse wraps academic warning records.
type AcademicWarningsResponse struct {
	CurrentTermID string                `json:"currentTermId,omitempty"`
	Items         []AcademicWarningItem `json:"items"`
}

// TextbookItem represents one course textbook entry.
type TextbookItem struct {
	CourseName   string `json:"courseName,omitempty"`
	CourseNature string `json:"courseNature,omitempty"`
	TextbookName string `json:"textbookName"`
	Author       string `json:"author,omitempty"`
	ISBN         string `json:"isbn,omitempty"`
	Publisher    string `json:"publisher,omitempty"`
	Edition      string `json:"edition,omitempty"`
	UnitPrice    string `json:"unitPrice,omitempty"`
}

// TextbooksResponse wraps course textbook records.
type TextbooksResponse struct {
	TermID string         `json:"termId"`
	Items  []TextbookItem `json:"items"`
}

// NamedOption represents a simple ID + display name option.
type NamedOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ClassroomMetaResponse provides campuses, buildings, room types, and date bounds for idle room lookup.
type ClassroomMetaResponse struct {
	TermID    string        `json:"termId,omitempty"`
	CampusID  string        `json:"campusId,omitempty"`
	StartDate    string        `json:"startDate,omitempty"`
	EndDate      string        `json:"endDate,omitempty"`
	WeekStartDay int           `json:"weekStartDay,omitempty"`
	Campuses     []NamedOption `json:"campuses"`
	Buildings []NamedOption `json:"buildings"`
	TimeSlots []TimeSlot    `json:"timeSlots"`
}

// IdleClassroomItem represents one idle classroom record.
type IdleClassroomItem struct {
	Name             string `json:"name"`
	SeatCount        string `json:"seatCount,omitempty"`
	Floor            string `json:"floor,omitempty"`
	OccupiedSections string `json:"occupiedSections,omitempty"`
}

// IdleClassroomsResponse wraps idle classroom query results.
type IdleClassroomsResponse struct {
	Date       string              `json:"date"`
	StartNode  string              `json:"startNode"`
	EndNode    string              `json:"endNode"`
	CampusID   string              `json:"campusId,omitempty"`
	BuildingID string              `json:"buildingId,omitempty"`
	Items      []IdleClassroomItem `json:"items"`
}

// APIError is a typed domain error mapped cleanly to HTTP status and machine error code.
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
	Data       any
	Err        error
}

func (e *APIError) Error() string {
	if e.Err != nil {
		return e.Code + ": " + e.Message + " (" + e.Err.Error() + ")"
	}
	return e.Code + ": " + e.Message
}

func (e *APIError) Unwrap() error {
	return e.Err
}

// NewAPIError constructs a structured domain error.
func NewAPIError(status int, code, message string, err error) *APIError {
	return &APIError{
		HTTPStatus: status,
		Code:       code,
		Message:    message,
		Err:        err,
	}
}
