#!/usr/bin/env python3
"""Generates charts/trikor/dashboards/trikor.json (the Grafana dashboard). Run: make dashboard.

Edit this file, not the JSON. Every query must work on trikor serve's /metrics (README).
"""
import json, sys
DS = {"type": "prometheus", "uid": "${datasource}"}
F = 'cluster=~"$cluster",namespace=~"$namespace"'
panels, pid = [], [0]
def nid():
    pid[0] += 1; return pid[0]
def target(expr, legend="", instant=False, fmt="time_series", ref="A"):
    t = {"datasource": DS, "expr": expr, "refId": ref, "legendFormat": legend}
    if instant: t.update({"instant": True, "range": False, "format": fmt})
    return t
def stat(title, expr, x, y, unit, desc, w=4, decimals=None, thresholds=None):
    d = {"id": nid(), "type": "stat", "title": title, "description": desc, "datasource": DS,
         "gridPos": {"h": 4, "w": w, "x": x, "y": y}, "targets": [target(expr, instant=True)],
         "options": {"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "value", "graphMode": "none", "textMode": "value"},
         "fieldConfig": {"defaults": {"unit": unit, "thresholds": thresholds or {"mode": "absolute", "steps": [{"color": "blue", "value": None}]}}, "overrides": []}}
    if decimals is not None: d["fieldConfig"]["defaults"]["decimals"] = decimals
    panels.append(d)
def row(title, y):
    panels.append({"id": nid(), "type": "row", "title": title, "collapsed": False, "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}, "panels": []})
def table(title, targets, x, y, w, h, desc, renames, units, sort):
    overrides = [{"matcher": {"id": "byName", "options": n}, "properties": [{"id": "unit", "value": u}]} for n, u in units.items()]
    panels.append({"id": nid(), "type": "table", "title": title, "description": desc, "datasource": DS,
        "gridPos": {"h": h, "w": w, "x": x, "y": y}, "targets": targets,
        "transformations": [{"id": "merge", "options": {}},
                            {"id": "organize", "options": {"excludeByName": {"Time": True}, "renameByName": renames}}],
        "options": {"showHeader": True, "sortBy": [{"displayName": sort, "desc": True}]},
        "fieldConfig": {"defaults": {}, "overrides": overrides}})

y = 0
row("Overview", y); y += 1
stat("Potential savings", f"sum(trikor_workload_monthly_savings_dollars{{{F}}})", 0, y, "currencyUSD",
     "Estimated monthly saving if every recommendation is applied (from the recommender, not billing).", decimals=2,
     thresholds={"mode": "absolute", "steps": [{"color": "green", "value": None}]})
stat("Idle cost", f"sum(trikor_container_idle_cost_monthly_dollars{{{F}}})", 4, y, "currencyUSD",
     "Estimated monthly cost of requested-but-unused CPU and memory.", decimals=2,
     thresholds={"mode": "absolute", "steps": [{"color": "orange", "value": None}]})
stat("Recommended", f'count(trikor_workload_monthly_savings_dollars{{{F}}}) or vector(0)', 8, y, "none", "Workloads with a recommendation.")
stat("Skipped", f'count(trikor_workload_skipped{{{F}}}) or vector(0)', 12, y, "none", "Workloads trikor will not resize (see Skip reasons).")
stat("Last scan", 'time() - max(trikor_last_scan_timestamp_seconds{cluster=~"$cluster"})', 16, y, "s", "Time since the last successful scan.",
     thresholds={"mode": "absolute", "steps": [{"color": "green", "value": None}, {"color": "orange", "value": 7200}, {"color": "red", "value": 21600}]})
stat("Scan health", 'min(trikor_last_scan_success{cluster=~"$cluster"})', 20, y, "none", "1 = the last scan succeeded; 0 = failing (previous result still shown).",
     thresholds={"mode": "absolute", "steps": [{"color": "red", "value": None}, {"color": "green", "value": 1}]})
y += 4

panels.append({"id": nid(), "type": "timeseries", "title": "Potential savings and idle cost over time", "datasource": DS,
    "gridPos": {"h": 8, "w": 12, "x": 0, "y": y},
    "targets": [target(f"sum(trikor_workload_monthly_savings_dollars{{{F}}})", "potential savings"),
                target(f"sum(trikor_container_idle_cost_monthly_dollars{{{F}}})", "idle cost", ref="B")],
    "fieldConfig": {"defaults": {"unit": "currencyUSD", "custom": {"fillOpacity": 10}}, "overrides": []}})
panels.append({"id": nid(), "type": "bargauge", "title": "Idle cost by namespace", "datasource": DS,
    "gridPos": {"h": 8, "w": 12, "x": 12, "y": y},
    "targets": [target(f"sort_desc(sum by (namespace) (trikor_container_idle_cost_monthly_dollars{{{F}}}))", "{{namespace}}", instant=True)],
    "options": {"orientation": "horizontal", "displayMode": "gradient", "reduceOptions": {"calcs": ["lastNotNull"]}},
    "fieldConfig": {"defaults": {"unit": "currencyUSD", "decimals": 2}, "overrides": []}})
y += 8

row("Recommendations", y); y += 1
by = "namespace, kind, workload"
table("Savings by workload",
      [target(f"sum by ({by}, confidence) (trikor_workload_monthly_savings_dollars{{{F}}})", instant=True, fmt="table")],
      0, y, 24, 8, "Every workload with a recommendation. Apply with `trikor pr` or the prs CronJob.",
      {"Value": "Saving $/month"}, {"Saving $/month": "currencyUSD"}, "Saving $/month")
y += 8
byc = "namespace, workload, container"
for i, (res, unit) in enumerate([("cpu", "cores"), ("memory", "bytes")]):
    table(f"{res.upper()}: requested vs recommended vs used",
          [target(f'sum by ({byc}) (trikor_container_requests{{{F},resource="{res}"}})', instant=True, fmt="table", ref="A"),
           target(f'sum by ({byc}) (trikor_container_recommended_requests{{{F},resource="{res}"}})', instant=True, fmt="table", ref="B"),
           target(f'max by ({byc}) (trikor_container_usage{{{F},resource="{res}",quantile="0.95"}})', instant=True, fmt="table", ref="C"),
           target(f'max by ({byc}) (trikor_container_usage{{{F},resource="{res}",quantile="1"}})', instant=True, fmt="table", ref="D")],
          12 * i, y, 12, 10, "Recommended is empty for skipped workloads.",
          {"Value #A": "Requested", "Value #B": "Recommended", "Value #C": "Used p95", "Value #D": "Used max"},
          {n: ("none" if unit == "cores" else "bytes") for n in ["Requested", "Recommended", "Used p95", "Used max"]}, "Requested")
y += 10

row("Why workloads are skipped", y); y += 1
panels.append({"id": nid(), "type": "piechart", "title": "Skip reasons", "datasource": DS,
    "gridPos": {"h": 8, "w": 8, "x": 0, "y": y},
    "targets": [target(f"count by (reason) (trikor_workload_skipped{{{F}}})", "{{reason}}", instant=True)],
    "options": {"legend": {"displayMode": "table", "placement": "right", "values": ["value"]}, "reduceOptions": {"calcs": ["lastNotNull"]}},
    "fieldConfig": {"defaults": {}, "overrides": []}})
table("Skipped workloads", [target(f"max by ({by}, reason) (trikor_workload_skipped{{{F}}})", instant=True, fmt="table")],
      8, y, 8, 8, "low_coverage: not enough Prometheus history yet; below_min_saving: under policy.minMonthlySaving; vpa_active: a VPA owns requests.",
      {"Value": "Skipped"}, {}, "namespace")
table("Lowest data coverage", [target(f"bottomk(15, min by ({byc}) (trikor_container_data_coverage_ratio{{{F}}}))", instant=True, fmt="table")],
      16, y, 8, 8, "Fraction of the window with usage samples; trikor needs policy.minCoverage (default 80%).",
      {"Value": "Coverage"}, {"Coverage": "percentunit"}, "Coverage")
y += 8

row("By team (cost allocation)", y); y += 1
J = 'on(cluster,namespace,kind,workload) group_left(allocation_group) trikor_workload_allocation{cluster=~"$cluster"}'
table("Savings and idle cost by allocation group",
      [target(f"sum by (allocation_group) (trikor_workload_monthly_savings_dollars{{{F}}} * {J})", instant=True, fmt="table", ref="A"),
       target(f"sum by (allocation_group) (trikor_container_idle_cost_monthly_dollars{{{F}}} * {J})", instant=True, fmt="table", ref="B")],
      0, y, 24, 8,
      "Grouped by the first costAllocation.labels key (e.g. team): the workload's label, else its namespace's. Empty until costAllocation.labels is set in the trikor config.",
      {"allocation_group": "Group", "Value #A": "Saving $/month", "Value #B": "Idle $/month"},
      {"Saving $/month": "currencyUSD", "Idle $/month": "currencyUSD"}, "Saving $/month")
y += 8

dash = {
    "title": "trikor", "uid": "trikor-overview", "tags": ["trikor", "kubernetes", "cost", "rightsizing"],
    "description": "trikor rightsizing: potential savings, idle cost, requested vs recommended vs used, and why workloads are skipped. Numbers are estimates from requests and node prices, not billing.",
    "timezone": "browser", "schemaVersion": 39, "version": 1, "editable": True, "refresh": "5m",
    "time": {"from": "now-7d", "to": "now"},
    "templating": {"list": [
        {"name": "datasource", "label": "Prometheus", "type": "datasource", "query": "prometheus", "current": {}, "hide": 0},
        {"name": "cluster", "label": "Cluster", "type": "query", "datasource": DS, "query": {"query": "label_values(trikor_info, cluster)", "refId": "cluster"},
         "refresh": 2, "includeAll": True, "multi": True, "allValue": ".*", "current": {}, "sort": 1},
        {"name": "namespace", "label": "Namespace", "type": "query", "datasource": DS,
         "query": {"query": 'label_values(trikor_container_requests{cluster=~"$cluster"}, namespace)', "refId": "namespace"},
         "refresh": 2, "includeAll": True, "multi": True, "allValue": ".*", "current": {}, "sort": 1},
    ]},
    "annotations": {"list": []}, "links": [{"title": "trikor", "type": "link", "url": "https://github.com/trikorai/trikor", "targetBlank": True}],
    "panels": panels,
}
json.dump(dash, open(sys.argv[1], "w"), indent=2)
open(sys.argv[1], "a").write("\n")
print(len(panels), "panels")
