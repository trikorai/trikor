package pricing

import (
	"context"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestEmbeddedTables(t *testing.T) {
	loaders := map[string]func() (Table, error){"gcp": GCPTable, "aws": AWSTable, "azure": AzureTable}
	for name, load := range loaders {
		t.Run(name, func(t *testing.T) {
			tbl, err := load()
			if err != nil {
				t.Fatal(err)
			}
			if tbl.Provider != name {
				t.Errorf("provider = %q, want %q", tbl.Provider, name)
			}
			if len(tbl.Families) == 0 {
				t.Fatal("no families")
			}
			for fam, r := range tbl.Families {
				if r.CPUCoreHour <= 0 || r.MemGiBHour <= 0 {
					t.Errorf("family %s has non-positive rates %+v", fam, r)
				}
			}
		})
	}
}

func TestLookup(t *testing.T) {
	tbl := Table{Default: "e2", Families: map[string]Rates{
		"e2": {1, 0.1}, "n2": {2, 0.2}, "m5": {3, 0.3}, "d_v3": {4, 0.4}, "b": {5, 0.5},
	}}
	tests := []struct {
		in     string
		want   Rates
		wantOK bool
	}{
		{"n2-standard-8", Rates{2, 0.2}, true},
		{"e2-medium", Rates{1, 0.1}, true},
		{"m5.large", Rates{3, 0.3}, true},
		{"M5.Large", Rates{3, 0.3}, true},
		{"m6i.large", Rates{1, 0.1}, false},
		{"Standard_D4s_v3", Rates{4, 0.4}, true},
		{"Standard_B2s", Rates{5, 0.5}, true},
		{"Standard_E4s_v5", Rates{1, 0.1}, false},
		{"", Rates{1, 0.1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, ok := tbl.Lookup(tt.in)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("Lookup(%q) = %+v, %v", tt.in, got, ok)
			}
		})
	}
}

func TestBlend(t *testing.T) {
	tbl := Table{Default: "e2", Families: map[string]Rates{"e2": {1, 0.1}, "n2": {2, 0.2}}}
	tests := []struct {
		name        string
		nodes       []Node
		want        Rates
		wantUnknown []string
	}{
		{"no nodes → default", nil, Rates{1, 0.1}, nil},
		{"single family", []Node{{InstanceType: "n2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30}}, Rates{2, 0.2}, nil},
		{
			"capacity weighted",
			// 4 cores @1 + 12 cores @2 = 28/16 = 1.75; 16GiB @0.1 + 48GiB @0.2 = 11.2/64 = 0.175
			[]Node{{InstanceType: "e2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30}, {InstanceType: "n2-standard-12", CPUMilli: 12000, MemBytes: 48 << 30}},
			Rates{1.75, 0.175}, nil,
		},
		{
			"unknown types reported once, priced at default",
			[]Node{
				{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30},
				{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30},
				{InstanceType: "", CPUMilli: 2000, MemBytes: 8 << 30},
			},
			Rates{1, 0.1}, []string{"m5.large", ""},
		},
		{
			// DefaultSpotDiscount 0.6 → a spot node pays 0.4 of on-demand.
			"spot node is discounted",
			[]Node{{InstanceType: "n2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30, Spot: true}},
			Rates{2 * 0.4, 0.2 * 0.4}, nil,
		},
		{
			// 4 cores spot @0.8 + 4 cores on-demand @2 = 11.2/8 = 1.4; mem 16GiB @0.08 + 16GiB @0.2 = 4.48/32 = 0.14
			"spot and on-demand blend by capacity",
			[]Node{
				{InstanceType: "n2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30, Spot: true},
				{InstanceType: "n2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30},
			},
			Rates{1.4, 0.14}, nil,
		},
		{
			"unknown spot node is discounted from the default",
			[]Node{{InstanceType: "mystery", CPUMilli: 1000, MemBytes: 1 << 30, Spot: true}},
			Rates{0.4, 0.04}, []string{"mystery"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, unknown := tbl.Blend(tt.nodes)
			if !near(got.CPUCoreHour, tt.want.CPUCoreHour) || !near(got.MemGiBHour, tt.want.MemGiBHour) {
				t.Errorf("rates = %+v, want %+v", got, tt.want)
			}
			if !reflect.DeepEqual(unknown, tt.wantUnknown) {
				t.Errorf("unknown = %q, want %q", unknown, tt.wantUnknown)
			}
		})
	}
}

func TestGPUIdleMonthly(t *testing.T) {
	if GPUIdleMonthly(nil) != 0 {
		t.Fatal("nil")
	}
	g := &domain.GPUStats{Requested: 2, IdleHoursPct: 0.5}
	want := 2 * 0.5 * ApproxGPUHourlyUSD * HoursPerMonth
	if got := GPUIdleMonthly(g); !near(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestBlendTableSpotDiscountOverride(t *testing.T) {
	tbl := Table{Default: "e2", SpotDiscount: 0.5, Families: map[string]Rates{"e2": {1, 0.1}}}
	got, _ := tbl.Blend([]Node{{InstanceType: "e2-medium", CPUMilli: 1000, MemBytes: 1 << 30, Spot: true}})
	if !near(got.CPUCoreHour, 0.5) || !near(got.MemGiBHour, 0.05) {
		t.Errorf("rates = %+v, want half of on-demand", got)
	}
}

func TestCatalogBlend(t *testing.T) {
	cat := Catalog{tables: map[string]Table{
		"gcp":   {Provider: "gcp", Default: "e2", Families: map[string]Rates{"e2": {1, 0.1}}},
		"aws":   {Provider: "aws", Default: "m5", Families: map[string]Rates{"m5": {3, 0.3}}},
		"azure": {Provider: "azure", Default: "d_v3", Families: map[string]Rates{"d_v3": {5, 0.5}}},
	}}
	tests := []struct {
		name        string
		nodes       []Node
		want        Rates
		wantUnknown []string
	}{
		{"no nodes → gcp default", nil, Rates{1, 0.1}, nil},
		{"aws only", []Node{{InstanceType: "m5.xlarge", CPUMilli: 4000, MemBytes: 16 << 30}}, Rates{3, 0.3}, nil},
		{"azure only", []Node{{InstanceType: "Standard_D4s_v3", CPUMilli: 4000, MemBytes: 16 << 30}}, Rates{5, 0.5}, nil},
		{
			// 2 cores @1 + 2 cores @3 → 2; 8GiB @0.1 + 8GiB @0.3 → 0.2
			"mixed clouds",
			[]Node{
				{InstanceType: "e2-standard-2", CPUMilli: 2000, MemBytes: 8 << 30},
				{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30},
			},
			Rates{2, 0.2}, nil,
		},
		{
			"unknown family priced at its own provider default and reported",
			[]Node{{InstanceType: "z9.large", CPUMilli: 2000, MemBytes: 8 << 30}},
			Rates{3, 0.3}, []string{"z9.large"},
		},
		{
			"spot discount applies per node",
			[]Node{{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30, Spot: true}},
			Rates{1.2, 0.12}, nil,
		},
		{"kind node is unknown", []Node{{InstanceType: "kind-node", CPUMilli: 1000, MemBytes: 1 << 30}}, Rates{1, 0.1}, []string{"kind-node"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, unknown := cat.Blend(tt.nodes)
			if !near(got.CPUCoreHour, tt.want.CPUCoreHour) || !near(got.MemGiBHour, tt.want.MemGiBHour) {
				t.Errorf("rates = %+v, want %+v", got, tt.want)
			}
			if !reflect.DeepEqual(unknown, tt.wantUnknown) {
				t.Errorf("unknown = %q, want %q", unknown, tt.wantUnknown)
			}
		})
	}
}

func TestDefaultCatalog(t *testing.T) {
	cat, err := DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	got, unknown := cat.Blend([]Node{
		{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30},
		{InstanceType: "Standard_D4s_v3", CPUMilli: 4000, MemBytes: 16 << 30},
		{InstanceType: "e2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30},
	})
	if len(unknown) != 0 || got.CPUCoreHour <= 0 || got.MemGiBHour <= 0 {
		t.Errorf("got %+v, unknown %q", got, unknown)
	}
}

func TestStaticUnitCost(t *testing.T) {
	cpu, mem, err := Static{Rates{0.03, 0.004}}.UnitCost(context.Background(), domain.WorkloadRef{})
	if err != nil || cpu != 0.03 || mem != 0.004 {
		t.Errorf("UnitCost = %v, %v, %v", cpu, mem, err)
	}
}

// RegionNotes says which region's list prices priced the nodes, per provider: the nodes' own
// region, another region (a fallback: the tables hold one region each), or an unknown region.
func TestRegionNotes(t *testing.T) {
	c, err := DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	n := func(it, region string) Node {
		return Node{InstanceType: it, Region: region, CPUMilli: 2000, MemBytes: 8 << 30}
	}
	tests := []struct {
		name  string
		nodes []Node
		want  []string
	}{
		{"matching region", []Node{n("m5.large", "us-east-1"), n("m5.xlarge", "us-east-1")},
			[]string{"AWS: us-east-1 list prices, the nodes' region"}},
		{"another region", []Node{n("m5.large", "ap-south-1"), n("c5.large", "eu-west-1"), n("m5.large", "ap-south-1")},
			[]string{"AWS: us-east-1 list prices used for nodes in ap-south-1, eu-west-1 (no embedded table for those regions; real prices there differ)"}},
		{"no region label", []Node{n("e2-standard-4", "")},
			[]string{"GCP: us-central1 list prices used for nodes without a region label (topology.kubernetes.io/region)"}},
		{"mixed, per provider", []Node{n("Standard_D4s_v3", "westeurope"), n("m5.large", "us-east-1"), n("m5.large", "")},
			[]string{
				"AWS: us-east-1 list prices, the nodes' region",
				"AWS: us-east-1 list prices used for nodes without a region label (topology.kubernetes.io/region)",
				"Azure: eastus list prices used for nodes in westeurope (no embedded table for that region; real prices there differ)",
			}},
		{"no instance type: not priced by a table, nothing to say", []Node{n("", "us-east-1")}, nil},
		{"none", nil, nil},
	}
	for _, tt := range tests {
		if got := c.RegionNotes(tt.nodes); !slices.Equal(got, tt.want) {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, got, tt.want)
		}
	}
	if got := c.TableRegion("m5.large"); got != "AWS us-east-1" {
		t.Errorf("TableRegion(m5.large) = %q", got)
	}
}
