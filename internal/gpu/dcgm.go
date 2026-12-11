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

package gpu

import (
	"context"
	"fmt"
	"io"
	"net/http"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// DCGM exporter fields G1 reads.
const (
	FieldSMActive     = "DCGM_FI_PROF_SM_ACTIVE"
	FieldDRAMActive   = "DCGM_FI_PROF_DRAM_ACTIVE"
	FieldTensorActive = "DCGM_FI_PROF_PIPE_TENSOR_ACTIVE"
	FieldEnergy       = "DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION" // mJ since the driver loaded
)

// DCGMValues are one GPU's DCGM exporter fields.
type DCGMValues struct {
	SMActive     Opt[float64]
	DRAMActive   Opt[float64]
	TensorActive Opt[float64]
	EnergyMJ     Opt[float64]
}

// DCGMSource gives the DCGM exporter's fields per GPU UUID.
type DCGMSource interface {
	Scrape(ctx context.Context) (map[string]DCGMValues, error)
}

// DCGMScraper reads a DCGM exporter's /metrics, normally the one on the same node.
type DCGMScraper struct {
	URL    string
	Client *http.Client
}

// Scrape implements DCGMSource.
func (s *DCGMScraper) Scrape(ctx context.Context) (map[string]DCGMValues, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/plain;version=0.0.4")
	c := s.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", s.URL, resp.Status)
	}
	return ParseDCGM(io.LimitReader(resp.Body, 32<<20))
}

// ParseDCGM reads the Prometheus text format of the DCGM exporter. Series are keyed by the UUID label;
// series of MIG instances (a GPU_I_ID label) are skipped: G1 judges whole GPUs only.
func ParseDCGM(r io.Reader) (map[string]DCGMValues, error) {
	p := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := p.TextToMetricFamilies(r)
	if err != nil {
		return nil, err
	}
	out := map[string]DCGMValues{}
	for name, set := range map[string]func(*DCGMValues, float64){
		FieldSMActive:     func(v *DCGMValues, x float64) { v.SMActive = Some(x) },
		FieldDRAMActive:   func(v *DCGMValues, x float64) { v.DRAMActive = Some(x) },
		FieldTensorActive: func(v *DCGMValues, x float64) { v.TensorActive = Some(x) },
		FieldEnergy:       func(v *DCGMValues, x float64) { v.EnergyMJ = Some(x) },
	} {
		f, ok := fams[name]
		if !ok {
			continue
		}
		for _, m := range f.GetMetric() {
			uuid, mig := "", false
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "UUID", "uuid":
					uuid = l.GetValue()
				case "GPU_I_ID":
					mig = l.GetValue() != ""
				}
			}
			if uuid == "" || mig {
				continue
			}
			v := out[uuid]
			set(&v, value(m))
			out[uuid] = v
		}
	}
	return out, nil
}

func value(m *dto.Metric) float64 {
	switch {
	case m.Gauge != nil:
		return m.GetGauge().GetValue()
	case m.Counter != nil:
		return m.GetCounter().GetValue()
	}
	return m.GetUntyped().GetValue()
}
