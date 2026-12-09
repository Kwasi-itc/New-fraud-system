package anomaly_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
)

type benchForest struct {
	raw  []byte
	m    *anomaly.Model
	rows [][]float64
}

var benchForests sync.Map

func forest(b *testing.B, trees, psi, depth, dim int) benchForest {
	key := fmt.Sprint(trees, psi, depth, dim)
	if f, ok := benchForests.Load(key); ok {
		return f.(benchForest)
	}
	inputs := make([]anomaly.Input, dim)
	for i := range inputs {
		inputs[i] = anomaly.Input{Name: fmt.Sprintf("f%d", i), Feature: i}
	}
	rows := anomalytest.GaussianRows(psi*2, dim, 1)
	raw, _ := anomalytest.Build("v", "sha256:"+strings.Repeat("cd", 32), inputs, rows, anomalytest.Options{Trees: trees, SampleSize: psi, MaxDepth: depth, Seed: 9, ParityVectors: 16})
	_, m, err := anomaly.LoadArtifact(raw, anomaly.DefaultLimits())
	if err != nil {
		b.Fatal(err)
	}
	f := benchForest{raw: raw, m: m, rows: rows}
	benchForests.Store(key, f)
	return f
}

// BenchmarkScore measures one score (the per-decision scoring cost of
// anomaly_score) at realistic sizes, with and without the path-based
// contributions used for evidence.
func BenchmarkScore(b *testing.B) {
	for _, c := range []struct{ trees, psi, depth, dim int }{
		{100, 256, 8, 20},
		{300, 256, 8, 50},
		{300, 4096, 12, 50},
	} {
		for _, contrib := range []bool{false, true} {
			name := fmt.Sprintf("trees=%d/psi=%d/depth=%d/inputs=%d/contrib=%v", c.trees, c.psi, c.depth, c.dim, contrib)
			b.Run(name, func(b *testing.B) {
				f := forest(b, c.trees, c.psi, c.depth, c.dim)
				s := f.m.NewScratch()
				missing := make([]bool, c.dim)
				b.ReportMetric(float64(f.m.NumNodes()), "nodes")
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := f.m.Score(f.rows[i%len(f.rows)], missing, s, contrib); err != nil {
						b.Fatal(err)
					}
					if contrib {
						_ = f.m.TopContributions(s, missing, 5)
					}
				}
			})
		}
	}
}

// BenchmarkLoadArtifact measures parse + validate + compile + parity check of
// a 300-tree artifact: the one-time cost per process when a model is loaded.
func BenchmarkLoadArtifact(b *testing.B) {
	f := forest(b, 300, 256, 8, 50)
	b.ReportMetric(float64(len(f.raw)), "artifact_bytes")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := anomaly.LoadArtifact(f.raw, anomaly.DefaultLimits()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkExplain measures what an explained decision adds: scoring with
// the path-shortening attribution plus rendering the explanation (ranking,
// statements, the JSON size check), against scoring alone. The inline cost
// is the difference between the two sub-benchmarks of the same model.
func BenchmarkExplain(b *testing.B) {
	for _, c := range []struct{ trees, psi, depth, dim int }{
		{100, 256, 8, 9},
		{200, 256, 8, 20},
		{300, 256, 8, 50},
	} {
		inputs := make([]anomaly.Input, c.dim)
		features := make([]anomaly.Feature, c.dim)
		for i := range inputs {
			inputs[i] = anomaly.Input{Name: fmt.Sprintf("f%d", i), Feature: i}
			features[i] = anomaly.Feature{Name: inputs[i].Name, Kind: anomaly.FeatureKindNumeric, Expression: fieldRef(inputs[i].Name)}
		}
		rows := anomalytest.GaussianRows(c.psi*4, c.dim, 1)
		_, a := anomalytest.Build("v", "sha256:"+strings.Repeat("cd", 32), inputs, rows, anomalytest.Options{Trees: c.trees, SampleSize: c.psi, MaxDepth: c.depth, Seed: 9, ParityVectors: 4, Explanation: true})
		m, err := anomaly.Compile(a)
		if err != nil {
			b.Fatal(err)
		}
		e := anomaly.NewExplainer(a, m, features)
		// Scored points: training-like rows with one input pushed out, so
		// explanations list features (the expensive path).
		points := anomalytest.GaussianRows(256, c.dim, 2)
		for i, p := range points {
			p[i%c.dim] = 6
		}
		missing := make([]bool, c.dim)
		prefix := fmt.Sprintf("trees=%d/depth=%d/inputs=%d", c.trees, c.depth, c.dim)
		b.Run(prefix+"/score_only", func(b *testing.B) {
			s := m.NewScratch()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := m.Score(points[i%len(points)], missing, s, false); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(prefix+"/score_and_explain", func(b *testing.B) {
			s := m.NewScratch()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := m.Score(points[i%len(points)], missing, s, true); err != nil {
					b.Fatal(err)
				}
				_ = m.TopContributions(s, missing, 5)
				if ex := e.Explain(s, missing); ex.Status == "" {
					b.Fatal("no explanation")
				}
			}
		})
	}
}
