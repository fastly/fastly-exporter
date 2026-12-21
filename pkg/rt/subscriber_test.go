package rt_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastly/fastly-exporter/pkg/api"
	"github.com/fastly/fastly-exporter/pkg/filter"
	"github.com/fastly/fastly-exporter/pkg/prom"
	"github.com/fastly/fastly-exporter/pkg/rt"
	"github.com/prometheus/client_golang/prometheus"
)

func TestScrapeDuringRealtimeResponse(t *testing.T) {
	var f filter.Filter
	if err := f.Allow(`^fastly_rt_(hits|requests)_total$`); err != nil {
		t.Fatal(err)
	}
	registry := prom.NewRegistry("dev", "fastly", "rt", f)
	metrics := registry.MetricsFor("AAA")

	// Pause between updating hits and requests without adding a hook to Process.
	paused, resume := make(chan struct{}), make(chan struct{})
	pause := sync.OnceFunc(func() {
		close(paused)
		<-resume
	})
	metrics.Realtime.MissesTotal = prometheus.V2.NewCounterVec(prometheus.CounterVecOpts{
		CounterOpts: prometheus.CounterOpts{Name: "pause"},
		VariableLabels: prometheus.ConstrainedLabels{
			{Name: "service_id"},
			{Name: "service_name"},
			{Name: "datacenter", Constraint: func(s string) string {
				pause()
				return s
			}},
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newMockRealtimeClient(`{"Data":[{"datacenter":{"NYC":{"hits":1,"requests":1}}}]}`, `{}`)
	subscriber := rt.NewSubscriber(client, "unused", "AAA", metrics, rt.WithPostprocess(cancel))
	done := make(chan error, 1)
	go func() { done <- subscriber.RunRealtime(ctx) }()
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("subscriber did not reach the pause")
	}

	scraped := make(chan string, 1)
	go func() {
		w := httptest.NewRecorder()
		registry.ServeHTTP(w, httptest.NewRequest("GET", "/metrics?target=AAA", nil))
		scraped <- w.Body.String()
	}()

	select {
	case body := <-scraped:
		close(resume)
		t.Errorf("scrape returned mid-response: %s", body)
	case <-time.After(50 * time.Millisecond):
		close(resume)
		body := <-scraped
		for _, metric := range []string{"hits", "requests"} {
			want := "fastly_rt_" + metric + `_total{datacenter="NYC",service_id="AAA",service_name="AAA"} 1`
			if !strings.Contains(body, want) {
				t.Errorf("missing %q in %s", want, body)
			}
		}
	}
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRTSubscriberFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsystem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(rtResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunRealtime(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_"+subsystem+"_")
	assertMetricOutput(t, expectedRTMetricsOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestRTSubscriberAggOnlyFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsystem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(rtResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess), rt.WithAggregateOnly(true)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunRealtime(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_"+subsystem+"_")
	assertMetricOutput(t, expectedRTMetricsAggOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestOriginSubscriberFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsytem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(originsResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunOrigins(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_origin_")
	assertMetricOutput(t, expectedOriginsMetricsOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestOriginSubscriberAggOnlyFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsytem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(originsResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess), rt.WithAggregateOnly(true)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunOrigins(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_origin_")
	assertMetricOutput(t, expectedOriginsMetricsAggOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestDomainSubscriberFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsytem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(domainsResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunDomains(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_domain_")
	assertMetricOutput(t, expectedDomainsMetricsOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestDomainSubscriberAggOnlyFixture(t *testing.T) {
	var (
		namespace  = "testspace"
		subsystem  = "testsytem"
		registry   = prometheus.NewRegistry()
		nameFilter = filter.Filter{}
		metrics    = prom.NewMetrics(namespace, subsystem, nameFilter, registry)
	)

	// Set up a subscriber.
	var (
		client         = newMockRealtimeClient(domainsResponseFixture, `{}`)
		serviceID      = "my-service-id"
		serviceName    = "my-service-name"
		serviceVersion = 123
		cache          = &mockCache{}
		processed      = make(chan struct{})
		postprocess    = func() { close(processed) }
		options        = []rt.SubscriberOption{rt.WithMetadataProvider(cache), rt.WithPostprocess(postprocess), rt.WithAggregateOnly(true)}
		subscriber     = rt.NewSubscriber(client, "irrelevant token", serviceID, metrics, options...)
	)

	// Prep the mock cache.
	cache.update([]api.Service{{ID: serviceID, Name: serviceName, Version: serviceVersion}})

	// Tell the subscriber to fetch real-time stats.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- subscriber.RunDomains(ctx) }()

	// Block until the subscriber does finishes one fetch
	<-processed

	// Assert the Prometheus metrics.
	output := prometheusOutput(t, registry, namespace+"_domain_")
	assertMetricOutput(t, expectedDomainsMetricsAggOutputMap, output)

	// Kill the subscriber's goroutine, and wait for it to finish.
	cancel()
	err := <-errc
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
	case err != nil:
		t.Fatal(err)
	}
}

func TestSubscriberNoData(t *testing.T) {
	var (
		client      = newMockRealtimeClient(`{"Error": "No data available, please retry"}`, `{}`)
		registry    = prometheus.NewRegistry()
		metrics     = prom.NewMetrics("ns", "ss", filter.Filter{}, registry)
		processed   = make(chan struct{}, 100)
		postprocess = func() { processed <- struct{}{} }
		options     = []rt.SubscriberOption{rt.WithPostprocess(postprocess)}
		subscriber  = rt.NewSubscriber(client, "token", "service_id", metrics, options...)
	)
	go subscriber.RunRealtime(context.Background())

	<-processed // No data
	client.advance()
	<-processed // OK
	client.advance()
	<-processed // OK

	want := map[string]float64{
		`ns_ss_realtime_api_requests_total{result="no data",service_id="service_id",service_name="service_id"}`: 1,
		`ns_ss_realtime_api_requests_total{result="success",service_id="service_id",service_name="service_id"}`: 2,
	}
	have := prometheusOutput(t, registry, "ns_ss_realtime_api_requests_total")
	assertMetricOutput(t, want, have)
}

func TestBadTokenNoSpam(t *testing.T) {
	var (
		client     = &countingRealtimeClient{code: 403, response: `{"Error": "unauthorized"}`}
		metrics    = prom.NewMetrics("namespace", "subsystem", filter.Filter{}, prometheus.NewRegistry())
		subscriber = rt.NewSubscriber(client, "presumably bad token", "service ID", metrics)
	)
	go subscriber.RunRealtime(context.Background())

	time.Sleep(time.Second)

	if want, have := uint64(1), atomic.LoadUint64(&client.served); want != have {
		t.Fatalf("Unauthorized rt.fastly.com request count: want %d, have %d", want, have)
	}
}
