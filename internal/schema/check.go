package schema

// CheckV1 identifies the `trikor check -o json` document shape.
const CheckV1 = "trikor.check/v1"

// Check is the result of `trikor check`: the requested-resource cost change of a set of
// manifests against a baseline, and the guardrail findings. Same compatibility rules as v1
// recommendations: fields are only added; lists are [] when empty.
type Check struct {
	Schema string `json:"schema"`
	// Result is "pass" or "fail" (fail = an error finding, or a warning with fail_on "warn").
	Result string `json:"result"`
	FailOn string `json:"fail_on"` // error | warn | none
	// Mode is "diff" (compared with base) or "snapshot" (no baseline: every workload is checked
	// and nothing counts as an increase).
	Mode         string        `json:"mode"`
	Base         string        `json:"base"`        // the git ref or file compared against; "" in snapshot mode
	BaseCommit   string        `json:"base_commit"` // the merge base used with a git ref; "" otherwise
	Pricing      CheckPricing  `json:"pricing"`
	Budget       CheckBudget   `json:"budget"`
	Summary      CheckSummary  `json:"summary"`
	Findings     []Finding     `json:"findings"`
	Workloads    []CheckResult `json:"workloads"`
	SkippedFiles []Skipped     `json:"skipped"`
}

// CheckPricing are the static prices behind every cost figure.
type CheckPricing struct {
	Source         string  `json:"source"`
	CPUCoreHourUSD float64 `json:"cpu_core_hour_usd"`
	MemGiBHourUSD  float64 `json:"memory_gib_hour_usd"`
	DaemonSetNodes int     `json:"daemonset_nodes"` // nodes a DaemonSet is priced on
	Basis          string  `json:"basis"`
}

// CheckBudget is the configured limits; null = no limit.
type CheckBudget struct {
	MaxMonthlyIncreaseUSD         *float64 `json:"max_monthly_increase_usd"`
	MaxWorkloadMonthlyIncreaseUSD *float64 `json:"max_workload_monthly_increase_usd"`
}

// CheckSummary totals the workloads (changes are after − before; positive = more requested).
type CheckSummary struct {
	Workloads                  int     `json:"workloads"` // reported workloads (changed, added, removed; all in snapshot mode)
	Added                      int     `json:"added"`
	Changed                    int     `json:"changed"`
	Removed                    int     `json:"removed"`
	MonthlyCostChangeUSD       float64 `json:"monthly_cost_change_usd"` // estimate; positive = costs more
	CPURequestChangeMillicores int64   `json:"cpu_request_change_millicores"`
	MemoryRequestChangeBytes   int64   `json:"memory_request_change_bytes"`
	Errors                     int     `json:"errors"`
	Warnings                   int     `json:"warnings"`
}

// Finding is one rule violation. Workload is null for change-wide findings (the total budget).
type Finding struct {
	Rule      string    `json:"rule"`
	Severity  string    `json:"severity"` // error | warn
	Message   string    `json:"message"`
	Workload  *Workload `json:"workload"`
	Container string    `json:"container"`
	File      string    `json:"file"`
	Line      int       `json:"line"` // 1-based; 0 = unknown
}

// CheckResult is one workload's before/after footprint.
type CheckResult struct {
	Workload Workload   `json:"workload"`
	File     string     `json:"file"`
	Line     int        `json:"line"`
	Status   string     `json:"status"` // added | changed | removed | present (snapshot)
	Before   *Footprint `json:"before"` // null when added or in snapshot mode
	After    *Footprint `json:"after"`  // null when removed
	// CostEstimated is false for CronJobs and Jobs: their pods run only part of the time.
	CostEstimated              bool     `json:"cost_estimated"`
	MonthlyCostChangeUSD       float64  `json:"monthly_cost_change_usd"`
	CPURequestChangeMillicores int64    `json:"cpu_request_change_millicores"`
	MemoryRequestChangeBytes   int64    `json:"memory_request_change_bytes"`
	Notes                      []string `json:"notes"`
}

// Footprint is a workload's declared resources on one side of the change.
type Footprint struct {
	Replicas       int32            `json:"replicas"` // the replica count it is priced at
	MonthlyCostUSD float64          `json:"monthly_cost_usd"`
	Containers     []CheckContainer `json:"containers"`
}

// CheckContainer is one container's declared requests and limits.
type CheckContainer struct {
	Name      string    `json:"name"`
	Resources Resources `json:"resources"`
}

// Skipped is a file or document that could not be checked, and why.
type Skipped struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}
