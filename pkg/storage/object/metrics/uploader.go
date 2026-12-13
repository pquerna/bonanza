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
	uploaderPrometheusMetrics sync.Once

	uploaderContentsSizeBytes = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "uploader_contents_size_bytes",
			Help:      "Size of the contents of objects provided to UploadObject(), in bytes.",
			Buckets:   prometheus.ExponentialBuckets(1.0, 2.0, 22),
		},
		[]string{"backend"},
	)
	uploaderDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "uploader_duration_seconds",
			Help:      "Amount of time spent per UploadObject() operation, in seconds.",
			Buckets:   util.DecimalExponentialBuckets(-3, 6, 2),
		},
		[]string{"backend", "operation", "outcome", "grpc_code"},
	)
)

type uploader[TReference, TLease any] struct {
	base  object.Uploader[TReference, TLease]
	clock clock.Clock

	contentsSizeBytes           prometheus.Observer
	checkDurationSeconds        prometheus.ObserverVec
	attachLeasesDurationSeconds prometheus.ObserverVec
	writeDurationSeconds        prometheus.ObserverVec
}

// NewUploader creates a decorator for object.Uploader that exposes
// Prometheus metrics on the operations that are performed, labeled with
// the name of the backend.
//
// Operations are distinguished by what the caller provides: existence
// checks provide neither contents nor leases, operations that attach
// leases only provide leases, and writes provide contents.
func NewUploader[TReference, TLease any](base object.Uploader[TReference, TLease], clock clock.Clock, backend string) object.Uploader[TReference, TLease] {
	uploaderPrometheusMetrics.Do(func() {
		prometheus.MustRegister(uploaderContentsSizeBytes)
		prometheus.MustRegister(uploaderDurationSeconds)
	})

	return &uploader[TReference, TLease]{
		base:  base,
		clock: clock,

		contentsSizeBytes:           uploaderContentsSizeBytes.WithLabelValues(backend),
		checkDurationSeconds:        uploaderDurationSeconds.MustCurryWith(map[string]string{"backend": backend, "operation": "Check"}),
		attachLeasesDurationSeconds: uploaderDurationSeconds.MustCurryWith(map[string]string{"backend": backend, "operation": "AttachLeases"}),
		writeDurationSeconds:        uploaderDurationSeconds.MustCurryWith(map[string]string{"backend": backend, "operation": "Write"}),
	}
}

func (u *uploader[TReference, TLease]) UploadObject(ctx context.Context, reference TReference, contents *object.Contents, childrenLeases []TLease, wantContentsIfIncomplete bool) (object.UploadObjectResult[TLease], error) {
	durationSeconds := u.checkDurationSeconds
	if contents != nil {
		durationSeconds = u.writeDurationSeconds
		u.contentsSizeBytes.Observe(float64(len(contents.GetFullData())))
	} else if len(childrenLeases) > 0 {
		durationSeconds = u.attachLeasesDurationSeconds
	}

	timeStart := u.clock.Now()
	result, err := u.base.UploadObject(ctx, reference, contents, childrenLeases, wantContentsIfIncomplete)
	var outcome string
	switch result.(type) {
	case object.UploadObjectComplete[TLease]:
		outcome = "Complete"
	case object.UploadObjectIncomplete[TLease]:
		outcome = "Incomplete"
	case object.UploadObjectMissing[TLease]:
		outcome = "Missing"
	default:
		outcome = "Failed"
	}
	durationSeconds.WithLabelValues(outcome, status.Code(err).String()).Observe(u.clock.Now().Sub(timeStart).Seconds())
	return result, err
}
