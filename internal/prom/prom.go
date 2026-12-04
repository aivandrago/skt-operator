/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package prom reads per-node series from the Prometheus HTTP API (instant and range queries). Every SLO
// query in a TuningPolicy returns one series per node, label `node`.
package prom

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// NodeLabel is the label that names the node in every SLO series.
const NodeLabel = "node"

// Client queries one Prometheus.
type Client struct {
	URL  string
	HTTP *http.Client
}

// Querier is what the controller needs; tests use a fake.
type Querier interface {
	Instant(ctx context.Context, query string, at time.Time) (map[string]float64, error)
	Range(ctx context.Context, query string, start, end time.Time, step time.Duration) (map[string][]float64, error)
}

type response struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
			Values [][]any           `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func (c *Client) get(ctx context.Context, path string, params url.Values) (*response, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var r response
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("prometheus %s: HTTP %d: %w", path, resp.StatusCode, err)
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("prometheus %s: %s: %s", path, r.ErrorType, r.Error)
	}
	return &r, nil
}

func sample(v []any) float64 {
	if len(v) != 2 {
		return math.NaN()
	}
	s, ok := v[1].(string)
	if !ok {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

// Instant returns one value per node at the time at.
func (c *Client) Instant(ctx context.Context, query string, at time.Time) (map[string]float64, error) {
	r, err := c.get(ctx, "/api/v1/query", url.Values{"query": {query}, "time": {ts(at)}})
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, s := range r.Data.Result {
		if n := s.Metric[NodeLabel]; n != "" {
			out[n] = sample(s.Value)
		}
	}
	return out, nil
}

// Range returns, per node, one value per step from start to end; a step without a sample is NaN, so the
// slices of all nodes line up by index.
func (c *Client) Range(ctx context.Context, query string, start, end time.Time, step time.Duration) (
	map[string][]float64, error) {
	r, err := c.get(ctx, "/api/v1/query_range", url.Values{"query": {query}, "start": {ts(start)}, "end": {ts(end)},
		"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)}})
	if err != nil {
		return nil, err
	}
	n := int(end.Sub(start)/step) + 1
	out := map[string][]float64{}
	for _, s := range r.Data.Result {
		node := s.Metric[NodeLabel]
		if node == "" {
			continue
		}
		vals := make([]float64, n)
		for i := range vals {
			vals[i] = math.NaN()
		}
		for _, v := range s.Values {
			if len(v) != 2 {
				continue
			}
			t, ok := v[0].(float64)
			if !ok {
				continue
			}
			i := int(math.Round((t - float64(start.UnixMilli())/1000) / step.Seconds()))
			if i >= 0 && i < n {
				vals[i] = sample(v)
			}
		}
		out[node] = vals
	}
	return out, nil
}

func ts(t time.Time) string { return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', 3, 64) }

// Mean of the nodes' values at each index, skipping NaN; NaN where no node has a value.
func Mean(series map[string][]float64, nodes []string) []float64 {
	var n int
	for _, node := range nodes {
		n = max(n, len(series[node]))
	}
	out := make([]float64, n)
	for i := range out {
		var sum float64
		var k int
		for _, node := range nodes {
			s := series[node]
			if i < len(s) && !math.IsNaN(s[i]) {
				sum += s[i]
				k++
			}
		}
		out[i] = math.NaN()
		if k > 0 {
			out[i] = sum / float64(k)
		}
	}
	return out
}

// MeanAt averages an instant result over nodes; NaN if none has a value.
func MeanAt(v map[string]float64, nodes []string) float64 {
	var sum float64
	var k int
	for _, n := range nodes {
		if x, ok := v[n]; ok && !math.IsNaN(x) {
			sum += x
			k++
		}
	}
	if k == 0 {
		return math.NaN()
	}
	return sum / float64(k)
}
