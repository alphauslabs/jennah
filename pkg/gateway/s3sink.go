package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/golang/glog"
	"github.com/google/uuid"
)

// S3ObjectPutter is the minimal subset of *s3.Client used by S3AuditSink.
type S3ObjectPutter interface {
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// AuditS3Config configures S3AuditSink.
type AuditS3Config struct {
	Bucket        string
	Prefix        string
	Region        string
	FlushInterval time.Duration
	MaxBatchSize  int
	QueueSize     int
}

// S3AuditSink asynchronously batches gzipped JSONL gateway audit events to S3,
// partitioned by <prefix>/dt=YYYY-MM-DD/hr=HH/ent=<enterprise_id>/<uuid>.jsonl.gz.
type S3AuditSink struct {
	cfg       AuditS3Config
	putter    S3ObjectPutter
	now       func() time.Time
	ch        chan gatewaystore.Event
	done      chan struct{}
	closeOnce sync.Once
	dropped   atomic.Int64
}

// NewS3AuditSink constructs an S3AuditSink using ambient AWS SDK v2 credentials
// (IRSA, EKS Pod Identity, or EC2 instance role).
func NewS3AuditSink(ctx context.Context, cfg AuditS3Config) (*S3AuditSink, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if r := strings.TrimSpace(cfg.Region); r != "" {
		opts = append(opts, awsconfig.WithRegion(r))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gateway s3sink: load aws config: %w", err)
	}
	return NewS3AuditSinkWithClient(cfg, s3.NewFromConfig(awsCfg), time.Now), nil
}

// NewS3AuditSinkWithClient constructs an S3AuditSink backed by putter (used by
// tests and custom S3 endpoints).
func NewS3AuditSinkWithClient(cfg AuditS3Config, putter S3ObjectPutter, now func() time.Time) *S3AuditSink {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 30 * time.Second
	}
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = 500
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 4096
	}
	if now == nil {
		now = time.Now
	}
	cfg.Prefix = strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	s := &S3AuditSink{
		cfg:    cfg,
		putter: putter,
		now:    now,
		ch:     make(chan gatewaystore.Event, cfg.QueueSize),
		done:   make(chan struct{}),
	}
	go s.run()
	return s
}

// Enqueue schedules ev for batched S3 upload without blocking the caller.
func (s *S3AuditSink) Enqueue(ev gatewaystore.Event) {
	if s == nil {
		return
	}
	select {
	case s.ch <- ev:
	default:
		s.dropped.Add(1)
	}
}

// Dropped returns the number of events dropped because the sink queue was full.
func (s *S3AuditSink) Dropped() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

// Close flushes remaining buffered events and stops the background worker.
func (s *S3AuditSink) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		close(s.ch)
		<-s.done
	})
}

func (s *S3AuditSink) run() {
	defer close(s.done)
	ticker := time.NewTicker(s.cfg.FlushInterval)
	defer ticker.Stop()

	byEnt := map[string][]gatewaystore.Event{}
	total := 0
	flushAll := func() {
		for entID, batch := range byEnt {
			if len(batch) == 0 {
				continue
			}
			s.uploadBatch(entID, batch)
		}
		byEnt = map[string][]gatewaystore.Event{}
		total = 0
	}

	for {
		select {
		case ev, ok := <-s.ch:
			if !ok {
				flushAll()
				return
			}
			byEnt[ev.EnterpriseID] = append(byEnt[ev.EnterpriseID], ev)
			total++
			if total >= s.cfg.MaxBatchSize {
				flushAll()
			}
		case <-ticker.C:
			if total > 0 {
				flushAll()
			}
		}
	}
}

func (s *S3AuditSink) uploadBatch(enterpriseID string, batch []gatewaystore.Event) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	enc := json.NewEncoder(gz)
	for _, ev := range batch {
		if err := enc.Encode(ev); err != nil {
			glog.Warningf("gateway s3sink: encode event failed: %v", err)
			return
		}
	}
	if err := gz.Close(); err != nil {
		glog.Warningf("gateway s3sink: gzip close failed: %v", err)
		return
	}

	ts := s.now().UTC()
	part := fmt.Sprintf("dt=%s/hr=%02d/ent=%s/%s.jsonl.gz",
		ts.Format("2006-01-02"), ts.Hour(), enterpriseID, uuid.NewString())
	key := part
	if s.cfg.Prefix != "" {
		key = s.cfg.Prefix + "/" + part
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := s.putter.PutObject(ctx, &s3.PutObjectInput{
		Bucket:          aws.String(s.cfg.Bucket),
		Key:             aws.String(key),
		Body:            bytes.NewReader(buf.Bytes()),
		ContentType:     aws.String("application/x-ndjson"),
		ContentEncoding: aws.String("gzip"),
	})
	if err != nil {
		glog.Warningf("gateway s3sink: PutObject s3://%s/%s failed (%d events): %v",
			s.cfg.Bucket, key, len(batch), err)
	}
}
