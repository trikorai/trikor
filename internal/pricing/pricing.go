// Package pricing turns node instance types into per-core-hour and per-GiB-hour prices (docs/architecture.md §7).
package pricing

import (
	"context"
	_ "embed" // for //go:embed
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
)

//go:embed gcp.json
var gcpJSON []byte

//go:embed aws.json
var awsJSON []byte

//go:embed azure.json
var azureJSON []byte

// HoursPerMonth is the convention used for monthly cost (8760 / 12).
const HoursPerMonth = 730

// ApproxGPUHourlyUSD is a rough on-demand $/GPU-hour (GCP T4-class) for report-only
// idle-GPU cost. Not used by the recommender. Verify before quoting to customers.
const ApproxGPUHourlyUSD = 0.35

// GPUIdleMonthly estimates idle GPU spend: requested × idle fraction × hourly × 730.
// Returns 0 when there is no GPU signal. Report-only; never feeds PR numbers.
func GPUIdleMonthly(g *domain.GPUStats) float64 {
	if g == nil || g.Requested <= 0 || g.IdleHoursPct <= 0 {
		return 0
	}
	return float64(g.Requested) * g.IdleHoursPct * ApproxGPUHourlyUSD * HoursPerMonth
}

// DefaultSpotDiscount is the fraction taken off on-demand prices for spot/preemptible nodes
// when a Table does not set its own SpotDiscount. Real discounts vary by type, region and
// time (roughly 0.3–0.9); 0.6 is a deliberately conservative middle value.
const DefaultSpotDiscount = 0.6

// Rates is a price per CPU core-hour and per GiB-hour, in USD.
type Rates struct {
	CPUCoreHour float64 `json:"cpuCoreHour"`
	MemGiBHour  float64 `json:"memGiBHour"`
}

// Table holds per-family rates for one provider/region.
type Table struct {
	Provider     string           `json:"provider"`
	Region       string           `json:"region"`
	AsOf         string           `json:"asOf"`
	Default      string           `json:"default"`
	SpotDiscount float64          `json:"spotDiscount"` // 0 → DefaultSpotDiscount
	Families     map[string]Rates `json:"families"`
}

func loadTable(name string, data []byte) (Table, error) {
	var t Table
	if err := json.Unmarshal(data, &t); err != nil {
		return Table{}, fmt.Errorf("decode embedded %s prices: %w", name, err)
	}
	if _, ok := t.Families[t.Default]; !ok {
		return Table{}, fmt.Errorf("embedded %s prices: default family %q missing", name, t.Default)
	}
	return t, nil
}

// GCPTable returns the embedded GCP price table.
func GCPTable() (Table, error) { return loadTable("gcp", gcpJSON) }

// AWSTable returns the embedded (approximate) AWS price table.
func AWSTable() (Table, error) { return loadTable("aws", awsJSON) }

// AzureTable returns the embedded (approximate) Azure price table.
func AzureTable() (Table, error) { return loadTable("azure", azureJSON) }

// azureSize matches "standard_d4s_v3", "standard_b2s", "standard_e4-2s_v5" (lower-cased):
// series letters, core count, optional feature letters, optional _v<N>.
var azureSize = regexp.MustCompile(`^standard_([a-z]+)\d+(?:-\d+)?[a-z]*(?:_v(\d+))?$`)

// providerOf guesses the cloud from the shape of an instance type:
// "Standard_D4s_v3" is Azure, "m5.large" is AWS, "e2-standard-4" (and anything else) is GCP.
func providerOf(instanceType string) string {
	l := strings.ToLower(instanceType)
	switch {
	case l == "":
		return ""
	case strings.HasPrefix(l, "standard_"):
		return "azure"
	case strings.Contains(l, "."):
		return "aws"
	default:
		return "gcp"
	}
}

// familyOf returns the price-table key for an instance type, whichever cloud it is from:
// "e2-standard-4" → "e2", "m5.large" → "m5", "Standard_D4s_v3" → "d_v3", "Standard_B2s" → "b".
func familyOf(instanceType string) string {
	l := strings.ToLower(instanceType)
	switch providerOf(l) {
	case "azure":
		m := azureSize.FindStringSubmatch(l)
		if m == nil {
			return ""
		}
		if m[2] != "" {
			return m[1] + "_v" + m[2]
		}
		return m[1]
	case "aws":
		family, _, _ := strings.Cut(l, ".")
		return family
	default:
		family, _, _ := strings.Cut(l, "-")
		return family
	}
}

// Lookup returns rates for an instance type such as "e2-standard-4", "m5.large" or
// "Standard_D4s_v3". ok is false when the family is unknown and the default was used.
func (t Table) Lookup(instanceType string) (r Rates, ok bool) {
	if instanceType != "" {
		if r, ok := t.Families[familyOf(instanceType)]; ok {
			return r, true
		}
	}
	return t.Families[t.Default], false
}

func (t Table) spotDiscount() float64 {
	if t.SpotDiscount > 0 && t.SpotDiscount < 1 {
		return t.SpotDiscount
	}
	return DefaultSpotDiscount
}

// Node is the pricing input for one node; capacity weights the blend.
type Node struct {
	InstanceType string
	CPUMilli     int64
	MemBytes     int64
	Spot         bool   // priced at on-demand × (1 − SpotDiscount)
	Region       string // topology.kubernetes.io/region; "" = unknown. Reported, not priced: each table holds one region
}

// nodeRates prices one node from this table (spot-discounted when n.Spot).
func (t Table) nodeRates(n Node) (Rates, bool) {
	r, ok := t.Lookup(n.InstanceType)
	if n.Spot {
		f := 1 - t.spotDiscount()
		r = Rates{CPUCoreHour: r.CPUCoreHour * f, MemGiBHour: r.MemGiBHour * f}
	}
	return r, ok
}

// Blend returns capacity-weighted average rates across nodes, plus the
// instance types that were unknown and priced at the default family.
func (t Table) Blend(nodes []Node) (Rates, []string) {
	return blend(t.nodeRates, t.Families[t.Default], nodes)
}

// Catalog prices nodes from several providers' tables, picking the table by instance-type shape.
type Catalog struct{ tables map[string]Table }

// DefaultCatalog loads the embedded GCP, AWS and Azure tables.
func DefaultCatalog() (Catalog, error) {
	c := Catalog{tables: map[string]Table{}}
	for _, load := range []func() (Table, error){GCPTable, AWSTable, AzureTable} {
		t, err := load()
		if err != nil {
			return Catalog{}, err
		}
		c.tables[t.Provider] = t
	}
	return c, nil
}

// nodeRates routes a node to its provider's table; unrecognisable types use the GCP default.
func (c Catalog) nodeRates(n Node) (Rates, bool) {
	t, ok := c.tables[providerOf(n.InstanceType)]
	if !ok {
		t = c.tables["gcp"]
		r, _ := t.nodeRates(Node{Spot: n.Spot})
		return r, false
	}
	return t.nodeRates(n)
}

// Blend is Table.Blend across providers; the result for an empty node list is the GCP default.
func (c Catalog) Blend(nodes []Node) (Rates, []string) {
	gcp := c.tables["gcp"]
	return blend(c.nodeRates, gcp.Families[gcp.Default], nodes)
}

// providerNames are the providers as people write them.
var providerNames = map[string]string{"aws": "AWS", "gcp": "GCP", "azure": "Azure"}

// TableRegion names the table an instance type is priced from, e.g. "AWS us-east-1".
func (c Catalog) TableRegion(instanceType string) string {
	p := providerOf(instanceType)
	t, ok := c.tables[p]
	if !ok {
		p, t = "gcp", c.tables["gcp"]
	}
	return providerNames[p] + " " + t.Region
}

// RegionNotes says, per provider, which region's list prices priced nodes: the nodes' own region,
// or a fallback (each embedded table holds one region, and prices differ between regions), or an
// unknown region (no label). Nodes without an instance type are not priced from a table (see
// Blend's unknown types) and are left out. Deterministic: by provider, then own region, no
// label, other regions.
func (c Catalog) RegionNotes(nodes []Node) []string {
	type key struct{ provider, region string }
	seen := map[key]bool{}
	for _, n := range nodes {
		if n.InstanceType == "" {
			continue
		}
		p := providerOf(n.InstanceType)
		if _, ok := c.tables[p]; ok {
			seen[key{p, n.Region}] = true
		}
	}
	var notes []string
	for _, p := range slices.Sorted(maps.Keys(providerNames)) {
		t, ok := c.tables[p]
		if !ok {
			continue
		}
		var other []string
		match, unlabeled := false, false
		for k := range seen {
			switch {
			case k.provider != p:
			case k.region == t.Region:
				match = true
			case k.region == "":
				unlabeled = true
			default:
				other = append(other, k.region)
			}
		}
		name := providerNames[p]
		if match {
			notes = append(notes, fmt.Sprintf("%s: %s list prices, the nodes' region", name, t.Region))
		}
		if unlabeled {
			notes = append(notes, fmt.Sprintf("%s: %s list prices used for nodes without a region label (topology.kubernetes.io/region)", name, t.Region))
		}
		if len(other) > 0 {
			slices.Sort(other)
			those := "that region"
			if len(other) > 1 {
				those = "those regions"
			}
			notes = append(notes, fmt.Sprintf("%s: %s list prices used for nodes in %s (no embedded table for %s; real prices there differ)", name, t.Region, strings.Join(other, ", "), those))
		}
	}
	return notes
}

// blend averages price(n) weighted by node capacity. empty is used when there is no capacity.
func blend(price func(Node) (Rates, bool), empty Rates, nodes []Node) (Rates, []string) {
	var cpuCost, cpuCores, memCost, memGiB float64
	var unknown []string
	seen := map[string]bool{}
	for _, n := range nodes {
		r, ok := price(n)
		if !ok && !seen[n.InstanceType] {
			seen[n.InstanceType] = true
			unknown = append(unknown, n.InstanceType)
		}
		cores := float64(n.CPUMilli) / 1000
		gib := float64(n.MemBytes) / (1 << 30)
		// float64(...) stops the compiler fusing the multiply into the add (FMA on arm64), so
		// blended rates are bit-identical on every architecture.
		cpuCost += float64(r.CPUCoreHour * cores)
		cpuCores += cores
		memCost += float64(r.MemGiBHour * gib)
		memGiB += gib
	}
	out := empty
	if cpuCores > 0 {
		out.CPUCoreHour = cpuCost / cpuCores
	}
	if memGiB > 0 {
		out.MemGiBHour = memCost / memGiB
	}
	return out, unknown
}

// Source describes DefaultCatalog's prices, for the assumptions shown with every estimate.
const Source = "embedded on-demand list-price tables (GCP, AWS, Azure; unknown types at the GCP default family); spot nodes discounted"

// Static is a PriceModel with one rate for every workload (cluster-wide blend).
// Per-workload node weighting comes later (§7).
type Static struct{ Rates Rates }

// UnitCost implements the PriceModel seam.
func (s Static) UnitCost(_ context.Context, _ domain.WorkloadRef) (cpuCoreHour, memGiBHour float64, err error) {
	return s.Rates.CPUCoreHour, s.Rates.MemGiBHour, nil
}
