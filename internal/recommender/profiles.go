package recommender

import (
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
)

// Overrides changes some Policy fields; nil fields keep the value underneath.
type Overrides struct {
	CPUPercentile     *int
	CPUHeadroom       *float64
	MemHeadroom       *float64
	MaxReductionPerPR *float64
	MinCoverage       *float64
	CPULimits         *string
	MinMonthlySaving  *float64
	MinChangePct      *float64
	ThrottleThreshold *float64
	MinCPUMilli       *int64
	RoundCPUMilli     *int64
	MinMemBytes       *int64
	RoundMemBytes     *int64
	ReportOnly        *bool
	MissingRequests   *string
}

// Profiles are per-kind policy overlays. A workload gets its kind's profile (stateless for
// Deployments and DaemonSets, stateful for StatefulSets, cronjob for CronJobs and Jobs), then
// jvm if any container is a JVM, then gpu if any container requests a GPU; later wins per field.
type Profiles struct {
	Stateless Overrides
	Stateful  Overrides
	CronJob   Overrides
	JVM       Overrides
	GPU       Overrides
}

func ptr[T any](v T) *T { return &v }

// DefaultProfiles are the shipped overlays: more memory margin and smaller steps where state or
// a heap makes cuts riskier; GPU and CronJob workloads are report-only in v0.1.
func DefaultProfiles() Profiles {
	return Profiles{
		Stateful: Overrides{MemHeadroom: ptr(0.30), MaxReductionPerPR: ptr(0.25), MinCoverage: ptr(0.90)},
		// A CronJob's pods run only part of the window, so coverage is its duty cycle.
		CronJob: Overrides{ReportOnly: ptr(true), MinCoverage: ptr(0.02)},
		JVM:     Overrides{MemHeadroom: ptr(0.30), MaxReductionPerPR: ptr(0.25)},
		GPU:     Overrides{ReportOnly: ptr(true)},
	}
}

// Merge returns ps with every field user sets taking precedence.
func (ps Profiles) Merge(user Profiles) Profiles {
	return Profiles{
		Stateless: ps.Stateless.merge(user.Stateless),
		Stateful:  ps.Stateful.merge(user.Stateful),
		CronJob:   ps.CronJob.merge(user.CronJob),
		JVM:       ps.JVM.merge(user.JVM),
		GPU:       ps.GPU.merge(user.GPU),
	}
}

// PolicyFor resolves the policy for w: base, then the matching profiles in order. The applied
// profile names are recorded in Policy.Profile ("stateful+jvm").
func (ps Profiles) PolicyFor(base Policy, w domain.Workload) Policy {
	p := base
	var names []string
	apply := func(name string, o Overrides) {
		p = o.apply(p)
		names = append(names, name)
	}
	switch w.Ref.Kind {
	case domain.StatefulSet:
		apply("stateful", ps.Stateful)
	case domain.CronJob, domain.Job:
		apply("cronjob", ps.CronJob)
	default:
		apply("stateless", ps.Stateless)
	}
	if slices.ContainsFunc(w.Containers, func(c domain.Container) bool { return c.IsJVM }) {
		apply("jvm", ps.JVM)
	}
	if slices.ContainsFunc(w.Containers, func(c domain.Container) bool { return c.GPUs > 0 }) {
		apply("gpu", ps.GPU)
	}
	p.Profile = strings.Join(names, "+")
	return p
}

func (o Overrides) apply(p Policy) Policy {
	set(&p.CPUPercentile, o.CPUPercentile)
	set(&p.CPUHeadroom, o.CPUHeadroom)
	set(&p.MemHeadroom, o.MemHeadroom)
	set(&p.MaxReductionPerPR, o.MaxReductionPerPR)
	set(&p.MinCoverage, o.MinCoverage)
	set(&p.CPULimits, o.CPULimits)
	set(&p.MissingRequests, o.MissingRequests)
	set(&p.MinMonthlySaving, o.MinMonthlySaving)
	set(&p.MinChangePct, o.MinChangePct)
	set(&p.ThrottleThreshold, o.ThrottleThreshold)
	set(&p.MinCPUMilli, o.MinCPUMilli)
	set(&p.RoundCPUMilli, o.RoundCPUMilli)
	set(&p.MinMemBytes, o.MinMemBytes)
	set(&p.RoundMemBytes, o.RoundMemBytes)
	if o.ReportOnly != nil {
		p.ReportOnly = p.ReportOnly || *o.ReportOnly // an overlay can add report-only, never lift it
	}
	return p
}

func (o Overrides) merge(user Overrides) Overrides {
	pick(&o.CPUPercentile, user.CPUPercentile)
	pick(&o.CPUHeadroom, user.CPUHeadroom)
	pick(&o.MemHeadroom, user.MemHeadroom)
	pick(&o.MaxReductionPerPR, user.MaxReductionPerPR)
	pick(&o.MinCoverage, user.MinCoverage)
	pick(&o.CPULimits, user.CPULimits)
	pick(&o.MinMonthlySaving, user.MinMonthlySaving)
	pick(&o.MinChangePct, user.MinChangePct)
	pick(&o.ThrottleThreshold, user.ThrottleThreshold)
	pick(&o.MinCPUMilli, user.MinCPUMilli)
	pick(&o.RoundCPUMilli, user.RoundCPUMilli)
	pick(&o.MinMemBytes, user.MinMemBytes)
	pick(&o.RoundMemBytes, user.RoundMemBytes)
	pick(&o.ReportOnly, user.ReportOnly)
	return o
}

// set copies *v into *dst when v is set.
func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// pick replaces *dst with v when v is set.
func pick[T any](dst **T, v *T) {
	if v != nil {
		*dst = v
	}
}
