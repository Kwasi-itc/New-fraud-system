package casepkg

// OpenCaseCountCap bounds each open-case count: a count reads at most
// OpenCaseCountCap+1 index entries and a larger count is reported as the
// cap with Capped set.
const OpenCaseCountCap = 9999

// OpenCaseCounts are the cases that are not closed in the inboxes the caller
// can read (all inboxes for cases:access-all, otherwise the inboxes the user
// is a member of).
type OpenCaseCounts struct {
	Open       int64 `json:"open"`
	Unassigned int64 `json:"unassigned"`
	// Capped is true when either count exceeded Cap and is reported as Cap.
	Capped bool `json:"capped"`
	Cap    int  `json:"cap"`
}
