package evaluation

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	graphletHitIndexPrometheusMetrics sync.Once

	graphletHitIndexLookupsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "graphlet_hit_index_lookups_total",
			Help:      "Number of graphlet lookups for which the initial lookup result contained an index of graphlet hits, by outcome.",
		},
		[]string{"outcome"},
	)
	graphletHitIndexLookupsHit  = graphletHitIndexLookupsTotal.WithLabelValues("Hit")
	graphletHitIndexLookupsMiss = graphletHitIndexLookupsTotal.WithLabelValues("Miss")
)

func registerGraphletHitIndexMetrics() {
	graphletHitIndexPrometheusMetrics.Do(func() {
		prometheus.MustRegister(graphletHitIndexLookupsTotal)
	})
}
