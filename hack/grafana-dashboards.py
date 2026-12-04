#!/usr/bin/env python3
"""Generates config/grafana/*.json (Grafana dashboards for SKT, SPEC §14). Run after changing a panel:
    python3 hack/grafana-dashboards.py
The JSON is committed; Grafana imports it as is (datasource variable ${datasource})."""
import json
import os

OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "config", "grafana")
DS = {"type": "prometheus", "uid": "${datasource}"}


def target(expr, legend="", instant=False, fmt=None):
    t = {"datasource": DS, "expr": expr, "legendFormat": legend, "refId": "A"}
    if instant:
        t["instant"], t["range"] = True, False
    if fmt:
        t["format"] = fmt
    return t


class Board:
    def __init__(self, uid, title, desc, variables):
        self.uid, self.title, self.desc, self.vars = uid, title, desc, variables
        self.panels, self.y, self.x, self.row_h = [], 0, 0, 0

    def add(self, kind, title, targets, w=12, h=8, unit=None, desc="", **extra):
        if self.x + w > 24:
            self.y += self.row_h
            self.x, self.row_h = 0, 0
        refs = "ABCDEFGH"
        for i, t in enumerate(targets):
            t["refId"] = refs[i]
        p = {"id": len(self.panels) + 1, "type": kind, "title": title, "description": desc, "datasource": DS,
             "gridPos": {"x": self.x, "y": self.y, "w": w, "h": h}, "targets": targets,
             "fieldConfig": {"defaults": {}, "overrides": []}, "options": {}}
        if unit:
            p["fieldConfig"]["defaults"]["unit"] = unit
        for k, v in extra.items():
            if k == "defaults":
                p["fieldConfig"]["defaults"].update(v)
            else:
                p[k] = v
        self.panels.append(p)
        self.x += w
        self.row_h = max(self.row_h, h)

    def section(self, title):
        if self.x:
            self.y += self.row_h
            self.x, self.row_h = 0, 0
        self.panels.append({"id": len(self.panels) + 1, "type": "row", "title": title, "collapsed": False,
                            "gridPos": {"x": 0, "y": self.y, "w": 24, "h": 1}, "panels": []})
        self.y += 1

    def json(self):
        tmpl = [{"name": "datasource", "type": "datasource", "query": "prometheus", "label": "Prometheus"}]
        for name, query, multi in self.vars:
            tmpl.append({"name": name, "type": "query", "datasource": DS, "query": {"query": query, "refId": name},
                         "refresh": 2, "includeAll": multi, "multi": multi, "sort": 1,
                         **({"allValue": ".*"} if multi else {})})
        return {"uid": self.uid, "title": self.title, "description": self.desc, "tags": ["skt", "kernel"],
                "schemaVersion": 39, "editable": True, "time": {"from": "now-6h", "to": "now"}, "refresh": "30s",
                "templating": {"list": tmpl}, "panels": self.panels,
                "links": [{"title": "SKT dashboards", "type": "dashboards", "tags": ["skt"], "asDropdown": True}]}


def stat(b, title, expr, w=4, unit=None, desc="", thresholds=None):
    d = {}
    if thresholds:
        d["thresholds"] = {"mode": "absolute", "steps": thresholds}
        d["color"] = {"mode": "thresholds"}
    b.add("stat", title, [target(expr, instant=True)], w=w, h=4, unit=unit, desc=desc, defaults=d,
          options={"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "background", "graphMode": "none"})


GREEN_RED = [{"color": "green", "value": None}, {"color": "red", "value": 1}]


def overview():
    b = Board("skt-overview", "SKT · Cluster overview",
              "Where kernel bottlenecks are, what SKT proposes and how experiments end.",
              [("policy", 'label_values(hs_skt_pool_nodes, policy)', True)])
    stat(b, "Nodes with an agent", 'count(hs_skt_agent_info)')
    stat(b, "Nodes without an agent", 'sum(hs_skt_pool_nodes{agent="no",policy=~"$policy"}) or vector(0)',
         thresholds=GREEN_RED, desc="Selected by a TuningPolicy, but no agent report.")
    stat(b, "Counters-only nodes", 'count(hs_skt_agent_info{btf="false"}) or vector(0)',
         desc="No BTF: no eBPF probes (D4 EADDRNOTAVAIL, D6 RTT).",
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1}])
    stat(b, "Active symptoms", 'sum(hs_skt_symptom_active) or vector(0)',
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1}])
    stat(b, "Experiments running",
         'count(hs_skt_experiment_phase{phase=~"Canary|Evaluating|RollingOut",policy=~"$policy"}) or vector(0)')
    stat(b, "Waiting for a person",
         'count(hs_skt_experiment_phase{phase=~"AwaitingApproval|AwaitingRollout",policy=~"$policy"}) or vector(0)',
         thresholds=[{"color": "green", "value": None}, {"color": "blue", "value": 1}],
         desc="kubectl skt experiments; approve with kubectl skt approve [--rollout] <name>.")

    b.section("Symptoms")
    b.add("timeseries", "Nodes with an active symptom, by detector",
          [target('sum by (detector) (max by (node, detector) (hs_skt_symptom_active))', "{{detector}}")],
          w=12, defaults={"custom": {"drawStyle": "bars", "stacking": {"mode": "normal"}}, "decimals": 0})
    b.add("table", "Symptoms per pool", [target('hs_skt_pool_symptom_nodes{policy=~"$policy"}', instant=True,
                                                 fmt="table")], w=12,
          transformations=[{"id": "organize", "options": {"excludeByName": {"Time": True, "__name__": True},
                                                          "renameByName": {"Value": "nodes"}}}])
    b.add("table", "Top symptom rates (per second)",
          [target('topk(15, hs_skt_symptom_rate > 0)', instant=True, fmt="table")], w=24,
          transformations=[{"id": "organize", "options": {"excludeByName": {"Time": True, "__name__": True,
                                                                            "instance": True, "job": True},
                                                          "renameByName": {"Value": "rate/s"}}}],
          desc="Kernel counters behind each symptom; netns 0 is the host, pod names the pod's namespace.")

    b.section("Experiments")
    b.add("table", "Experiments", [target('hs_skt_experiment_phase{policy=~"$policy"}', instant=True, fmt="table"),
                                    target('hs_skt_experiment_verdict{policy=~"$policy"}', instant=True,
                                           fmt="table")], w=24,
          transformations=[{"id": "merge"},
                           {"id": "organize", "options": {"excludeByName": {"Time": True, "__name__": True,
                                                                            "Value #A": True, "Value #B": True,
                                                                            "instance": True, "job": True}}}])
    b.add("timeseries", "Rollbacks by reason (per hour)",
          [target('sum by (reason) (increase(hs_skt_rollbacks_total[1h]))', "{{reason}}")], w=12,
          defaults={"custom": {"drawStyle": "bars"}, "decimals": 0})
    b.add("timeseries", "Conflicts: values another owner holds (per hour)",
          [target('sum by (key, owner) (increase(hs_skt_conflicts_total[1h]))', "{{key}} · {{owner}}")], w=12,
          defaults={"custom": {"drawStyle": "bars"}, "decimals": 0},
          desc="owner=unknown: changed outside SKT, which then stops managing it (SPEC §11).")
    b.add("table", "Recommendations not applied yet",
          [target('hs_skt_recommendations', instant=True, fmt="table")], w=24,
          transformations=[{"id": "organize", "options": {"excludeByName": {"Time": True, "__name__": True,
                                                                            "Value": True, "instance": True,
                                                                            "job": True}}}])
    return b


def experiment():
    b = Board("skt-experiment", "SKT · Experiment", "One experiment: canary against control, SLO delta with its CI.",
              [("experiment", 'label_values(hs_skt_experiment_phase, experiment)', False)])
    sel = 'experiment="$experiment"'
    b.add("stat", "Phase", [target(f'hs_skt_experiment_phase{{{sel}}}', "{{phase}}", instant=True)], w=6, h=4,
          options={"textMode": "name", "reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "none"})
    b.add("stat", "Verdict", [target(f'hs_skt_experiment_verdict{{{sel}}}', "{{verdict}}", instant=True)], w=6, h=4,
          options={"textMode": "name", "reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "background"},
          fieldConfig={"defaults": {}, "overrides": [
              {"matcher": {"id": "byName", "options": n}, "properties": [{"id": "color", "value": {
                  "mode": "fixed", "fixedColor": c}}]} for n, c in
              [("improved", "green"), ("regressed", "red"), ("neutral", "blue"), ("inconclusive", "orange")]]})
    stat(b, "p99 latency delta", f'hs_skt_experiment_delta{{{sel},metric="p99_latency_s",quantile="estimate"}}',
         w=6, unit="percentunit", desc="Canary against control; negative is faster.",
         thresholds=[{"color": "green", "value": None}, {"color": "text", "value": 0},
                     {"color": "red", "value": 0.05}])
    stat(b, "Rollback took", f'hs_skt_experiment_rollback_seconds{{{sel}}}', w=6, unit="s",
         desc="Trigger to originals confirmed on every node; target ≤ 60 s (SPEC §12.8).",
         thresholds=[{"color": "green", "value": None}, {"color": "red", "value": 60}])
    b.add("timeseries", "SLO delta with 95% CI (canary − control)",
          [target(f'hs_skt_experiment_delta{{{sel},quantile="estimate"}}', "{{metric}}"),
           target(f'hs_skt_experiment_delta{{{sel},quantile="low"}}', "{{metric}} CI low"),
           target(f'hs_skt_experiment_delta{{{sel},quantile="high"}}', "{{metric}} CI high")], w=24, h=9,
          unit="percentunit", desc="The verdict is improved when the whole CI is below 0 for latency.",
          fieldConfig={"defaults": {"unit": "percentunit"}, "overrides": [
              {"matcher": {"id": "byRegexp", "options": ".*CI (low|high)"},
               "properties": [{"id": "custom.lineStyle", "value": {"fill": "dash", "dash": [6, 4]}}]}]})
    b.add("timeseries", "Symptom rate per node (the experiment's detector)",
          [target('sum by (node) (hs_skt_symptom_rate * on (detector) group_left() '
                  f'max by (detector) (hs_skt_experiment_phase{{{sel}}}))', "{{node}}")], w=24, h=9,
          desc="Canary nodes should drop after the change; control stays as it was.")
    return b


def node():
    b = Board("skt-node", "SKT · Node detail", "One node: detectors, kernel counters, held parameters, eBPF.",
              [("node", 'label_values(hs_skt_agent_info, node)', False)])
    sel = 'node="$node"'
    b.add("stat", "Agent", [target(f'hs_skt_agent_info{{{sel}}}', "{{version}} · {{mode}} · kernel {{kernel}} · "
                                   "BTF {{btf}}", instant=True)], w=24, h=3,
          options={"textMode": "name", "reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "none"})
    b.add("state-timeline", "Symptoms",
          [target(f'max by (detector, pod) (hs_skt_symptom_active{{{sel}}})', "{{detector}} {{pod}}")], w=24, h=7,
          defaults={"mappings": [{"type": "value", "options": {"0": {"text": "ok", "color": "green"},
                                                               "1": {"text": "active", "color": "red"}}}]})
    for det, title in [("listen-queue|conntrack|softnet", "D1–D3: listen queue, conntrack, softnet"),
                       ("ephemeral-ports|socket-memory|retransmits", "D4–D6: ports, socket memory, retransmits")]:
        b.add("timeseries", title + " (per second)",
              [target(f'sum by (detector, counter, pod) (hs_skt_symptom_rate{{{sel},detector=~"{det}"}})',
                      "{{detector}} {{counter}} {{pod}}")], w=12, unit="short")
    b.add("table", "Parameter values (host)",
          [target(f'hs_skt_parameter_value{{{sel}}}', instant=True, fmt="table")], w=12, h=10,
          transformations=[{"id": "organize", "options": {"excludeByName": {"Time": True, "__name__": True,
                                                                            "instance": True, "job": True,
                                                                            "node": True, "device": True}}}])
    b.add("timeseries", "Parameter changes",
          [target(f'changes(hs_skt_parameter_value{{{sel}}}[10m]) > 0', "{{key}}")], w=12, h=10,
          defaults={"custom": {"drawStyle": "points"}},
          desc="A change SKT did not make shows up here and as a conflict below.")
    b.add("timeseries", "Conflicts and agent errors (per hour)",
          [target(f'sum by (key, owner) (increase(hs_skt_conflicts_total{{{sel}}}[1h]))', "conflict {{key}} "
                  "{{owner}}"),
           target(f'sum by (stage) (increase(hs_skt_agent_errors_total{{{sel}}}[1h]))', "error {{stage}}")], w=24,
          defaults={"custom": {"drawStyle": "bars"}, "decimals": 0})
    return b


def main():
    os.makedirs(OUT, exist_ok=True)
    for b in (overview(), experiment(), node()):
        with open(os.path.join(OUT, b.uid + ".json"), "w") as f:
            json.dump(b.json(), f, indent=2, ensure_ascii=False)
            f.write("\n")
        print("wrote", b.uid)


if __name__ == "__main__":
    main()
