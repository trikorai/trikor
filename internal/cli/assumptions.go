package cli

import (
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
)

// assumptions records the inputs behind the estimates: where prices came from and the policy
// (safety margins) the recommender used. Nothing here is computed.
func assumptions(d *clusterData, source string, p recommender.Policy) schema.Assumptions {
	if source == "" {
		source = "unspecified"
	}
	return schema.Assumptions{
		Pricing: schema.Pricing{
			Source:                source,
			ClusterCPUCoreHourUSD: d.cpuRate,
			ClusterMemGiBHourUSD:  d.memRate,
			PerWorkloadNodeBlend:  len(d.ratesByRef) > 0,
			UnpricedInstanceTypes: uniqueTypes(d.unknownTypes),
			Regions:               d.priceRegions,
		},
		MetricGaps: d.metricGaps,
		Policy: schema.Policy{
			CPUPercentile:        p.CPUPercentile,
			CPUHeadroomPct:       p.CPUHeadroom * 100,
			MemHeadroomPct:       p.MemHeadroom * 100,
			MaxReductionPerPRPct: p.MaxReductionPerPR * 100,
			MinCoveragePct:       p.MinCoverage * 100,
			MinMonthlySavingUSD:  p.MinMonthlySaving,
			CPULimits:            p.CPULimits,
		},
	}
}
