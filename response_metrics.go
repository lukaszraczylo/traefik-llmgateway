package traefikllmgateway

import (
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	codeClassStreamCut = "stream_cut"
	codeClassCanceled  = "canceled"
)

type responseKey struct {
	endpoint string
	class    string
	stream   bool
}

type durationKey struct {
	endpoint string
	stream   bool
}

type durationHistogram struct {
	buckets  []int64
	overflow int64
	count    int64
	sum      float64
}

// responseStore counts finished requests. Its lock is taken once, after the response.
type responseStore struct {
	counts    map[responseKey]int64
	durations map[durationKey]*durationHistogram
	mu        sync.Mutex
}

func newResponseStore() *responseStore {
	return &responseStore{counts: make(map[responseKey]int64), durations: make(map[durationKey]*durationHistogram)}
}

// codeClass maps a status to the fixed set of code_class label values.
func codeClass(status int, streamCut bool) string {
	switch {
	case streamCut:
		return codeClassStreamCut
	case status == 0:
		return codeClassCanceled
	case status < 300:
		return "2xx"
	case status < 400:
		return "3xx"
	case status < 500:
		return "4xx"
	}
	return "5xx"
}

func (s *responseStore) observe(endpoint, class string, stream bool, d time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[responseKey{endpoint: endpoint, class: class, stream: stream}]++
	k := durationKey{endpoint: endpoint, stream: stream}
	h := s.durations[k]
	if h == nil {
		h = &durationHistogram{buckets: make([]int64, len(latencyBucketBounds))}
		s.durations[k] = h
	}
	observeLatencyBucket(h.buckets, &h.overflow, &h.sum, &h.count, d)
}

func (g *Gateway) writeResponseMetrics(m *metricWriter) {
	s := g.responses
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.counts) == 0 {
		return
	}
	keys := make([]responseKey, 0, len(s.counts))
	for k := range s.counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.endpoint != b.endpoint {
			return a.endpoint < b.endpoint
		}
		if a.class != b.class {
			return a.class < b.class
		}
		return !a.stream && b.stream
	})
	m.family("llmgateway_responses_total", "counter", "Responses the gateway finished, by endpoint, code class and stream. stream_cut is a stream that failed after it started."+aggregationNotePerProcess)
	for _, k := range keys {
		m.sampleInt("llmgateway_responses_total", []metricLabel{{"endpoint", k.endpoint}, {"code_class", k.class}, {"stream", strconv.FormatBool(k.stream)}}, s.counts[k])
	}
	durations := make([]durationKey, 0, len(s.durations))
	for k := range s.durations {
		durations = append(durations, k)
	}
	sort.Slice(durations, func(i, j int) bool {
		a, b := durations[i], durations[j]
		if a.endpoint != b.endpoint {
			return a.endpoint < b.endpoint
		}
		return !a.stream && b.stream
	})
	m.family("llmgateway_response_duration_seconds", "histogram", "Time from the arrival of a request to the end of its response, in seconds."+aggregationNotePerProcess)
	for _, k := range durations {
		h := s.durations[k]
		m.histogram("llmgateway_response_duration_seconds", []metricLabel{{"endpoint", k.endpoint}, {"stream", strconv.FormatBool(k.stream)}}, h.buckets, h.overflow, h.sum)
	}
}
