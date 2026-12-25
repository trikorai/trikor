package schema

// VerificationV1 identifies the `trikor verify -o json` document shape.
const VerificationV1 = "trikor.verification/v1"

// Verification compares a PR's baseline with the live cluster after the merge. Same
// compatibility rules as the other v1 documents: fields are only added; lists are [] when empty.
type Verification struct {
	Schema string `json:"schema"`
	// Result: "verified" (deployed, no regression), "regressed" (at least one regression), or
	// "inconclusive" (not deployed yet, drifted, missing, or not enough data: never a pass).
	Result                    string                `json:"result"`
	BaselineID                string                `json:"baseline_id"`
	RecordedAt                string                `json:"recorded_at"` // when the baseline was recorded
	CheckedAt                 string                `json:"checked_at"`
	Window                    string                `json:"window"` // the post-change usage window
	WindowNotes               []string              `json:"window_notes"`
	Thresholds                VerifyThresholds      `json:"thresholds"`
	Requested                 RequestedVerification `json:"requested_resources"`
	ReclaimableInfrastructure Availability          `json:"reclaimable_infrastructure"`
	VerifiedBilling           Availability          `json:"verified_billing"`
	Counts                    VerifyCounts          `json:"counts"`
	Workloads                 []VerifiedWorkload    `json:"workloads"`
}

// VerifyThresholds are the policy values the checks used.
type VerifyThresholds struct {
	MinCoverage          float64 `json:"min_coverage"`
	ThrottleThreshold    float64 `json:"throttle_threshold"`
	MemoryNearLimitRatio float64 `json:"memory_near_limit_ratio"`
}

// RequestedVerification is what the requested resources did: the change the PR expected and
// the change that is live, per pod × the live replica count (replica changes by an HPA are
// not the PR's doing, so both sides use the same count). Cost is an estimate at today's node
// prices, not billing.
type RequestedVerification struct {
	ExpectedCPUChangeMillicores int64   `json:"expected_cpu_change_millicores"`
	ExpectedMemoryChangeBytes   int64   `json:"expected_memory_change_bytes"`
	LiveCPUChangeMillicores     int64   `json:"live_cpu_change_millicores"`
	LiveMemoryChangeBytes       int64   `json:"live_memory_change_bytes"`
	EstimatedMonthlySavingUSD   float64 `json:"estimated_monthly_saving_usd"` // of the live change; positive = saving
	RecordedMonthlySavingUSD    float64 `json:"recorded_monthly_saving_usd"`  // what the PR estimated
	Kind                        string  `json:"kind"`                         // always "estimate"
	Basis                       string  `json:"basis"`
}

// VerifyCounts counts workloads by status.
type VerifyCounts struct {
	Verified         int `json:"verified"`
	Regressed        int `json:"regressed"`
	NotDeployed      int `json:"not_deployed"`
	Drifted          int `json:"drifted"`
	Missing          int `json:"missing"`
	InsufficientData int `json:"insufficient_data"`
}

// VerifiedWorkload is one workload's outcome.
type VerifiedWorkload struct {
	Workload Workload `json:"workload"`
	// Status: verified | regressed | not-deployed | drifted | missing | insufficient-data.
	Status     string              `json:"status"`
	Reason     string              `json:"reason"`
	Replicas   int32               `json:"replicas"` // live
	Findings   []VerifyFinding     `json:"findings"`
	Containers []VerifiedContainer `json:"containers"`
	// Rollback restores Before for every container; set when the workload regressed.
	Rollback *Rollback `json:"rollback"`
}

// VerifyFinding is one regression (error) or risk (warn) seen after the change.
type VerifyFinding struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"` // error = regression, warn = risk
	Container string `json:"container"`
	Message   string `json:"message"`
}

// VerifiedContainer sets a container's values side by side, with usage before and after.
type VerifiedContainer struct {
	Name        string    `json:"name"`
	Before      Resources `json:"before"`
	Expected    Resources `json:"expected"`
	Live        Resources `json:"live"`
	UsageBefore Usage     `json:"usage_before"`
	UsageAfter  Usage     `json:"usage_after"`
}

// Rollback is the suggested way back: revert the PR, or apply these values through Git.
type Rollback struct {
	Advice     string              `json:"advice"`
	Containers []RollbackContainer `json:"containers"`
}

// RollbackContainer is the value to restore for one container.
type RollbackContainer struct {
	Name    string    `json:"name"`
	Restore Resources `json:"restore"`
}
