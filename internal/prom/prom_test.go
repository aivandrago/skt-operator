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

package prom

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClient(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case q == "broken":
			_, _ = fmt.Fprint(w, `{"status":"error","errorType":"bad_data","error":"parse error"}`)
		case r.URL.Path == "/api/v1/query":
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[
				{"metric":{"node":"n1"},"value":[1800000000,"0.05"]},
				{"metric":{"node":"n2"},"value":[1800000000,"NaN"]},
				{"metric":{"pod":"x"},"value":[1800000000,"1"]}]}}`)
		case r.URL.Path == "/api/v1/query_range":
			// n2 misses the second step: the slices must still line up by index
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[
				{"metric":{"node":"n1"},"values":[[1800000000,"1"],[1800000030,"2"],[1800000060,"3"]]},
				{"metric":{"node":"n2"},"values":[[1800000000,"3"],[1800000060,"5"]]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL}
	ctx := context.Background()

	v, err := c.Instant(ctx, "lat", start)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 2 || v["n1"] != 0.05 || !math.IsNaN(v["n2"]) {
		t.Fatalf("instant: %v", v)
	}
	if got := MeanAt(v, []string{"n1", "n2"}); got != 0.05 {
		t.Errorf("MeanAt skips NaN: %v", got)
	}

	s, err := c.Range(ctx, "lat", start, start.Add(time.Minute), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(s["n1"]) != 3 || s["n2"][0] != 3 || !math.IsNaN(s["n2"][1]) || s["n2"][2] != 5 {
		t.Fatalf("range: %v", s)
	}
	m := Mean(s, []string{"n1", "n2"})
	if m[0] != 2 || m[1] != 2 || m[2] != 4 {
		t.Errorf("Mean: %v", m)
	}

	if _, err := c.Instant(ctx, "broken", start); err == nil {
		t.Error("an error response must fail")
	}
}
