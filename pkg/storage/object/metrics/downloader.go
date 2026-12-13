package metrics

import (
	"context"
	"sync"

	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/status"
)

var (
	downloaderPrometheusMetrics sync.Once

	downloaderContentsSizeBytes = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "downloader_contents_size_bytes",
			Help:      "Size of the contents of objects returned by DownloadObject(), in bytes.",
			Buckets:   prometheus.ExponentialBuckets(1.0, 2.0, 22),
		},
		[]string{"backend"},
	)
	downloaderDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "downloader_duration_seconds",
			Help:      "Amount of time spent per DownloadObject() operation, in seconds.",
			Buckets:   util.DecimalExponentialBuckets(-3, 6, 2),
		},
		[]string{"backend", "grpc_code"},
	)
)

type downloader[TReference any] struct {
	base  object.Downloader[TReference]
	clock clock.Clock

	contentsSizeBytes prometheus.Observer
	durationSeconds   prometheus.ObserverVec
}

// NewDownloader creates a decorator for object.Downloader that exposes
// Prometheus metrics on the operations that are performed, labeled with
// the name of the backend.
func NewDownloader[TReference any](base object.Downloader[TReference], clock clock.Clock, backend string) object.Downloader[TReference] {
	downloaderPrometheusMetrics.Do(func() {
		prometheus.MustRegister(downloaderContentsSizeBytes)
		prometheus.MustRegister(downloaderDurationSeconds)
	})

	return &downloader[TReference]{
		base:  base,
		clock: clock,

		contentsSizeBytes: downloaderContentsSizeBytes.WithLabelValues(backend),
		durationSeconds:   downloaderDurationSeconds.MustCurryWith(map[string]string{"backend": backend}),
	}
}

func (d *downloader[TReference]) DownloadObject(ctx context.Context, reference TReference) (*object.Contents, error) {
	timeStart := d.clock.Now()
	contents, err := d.base.DownloadObject(ctx, reference)
	d.durationSeconds.WithLabelValues(status.Code(err).String()).Observe(d.clock.Now().Sub(timeStart).Seconds())
	if err == nil {
		d.contentsSizeBytes.Observe(float64(len(contents.GetFullData())))
	}
	return contents, err
}
