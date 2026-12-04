package pkg

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestBlockedUserRequestScrapeAllowsUpdatesAndExpiry(t *testing.T) {
	collector := newUserRequestCollector()
	collector.enable(0)
	cutoff := time.Now().Add(-time.Hour)
	alice := userRequestLabels{user: "alice", cache: authCacheHit, authResult: "allowed"}
	bob := userRequestLabels{user: "bob", cache: authCacheHit, authResult: "allowed"}
	charlie := userRequestLabels{user: "charlie", cache: authCacheHit, authResult: "allowed"}
	idle := userRequestLabels{user: "idle", cache: authCacheMiss, authResult: authReasonPermissionDenied}
	collector.observe(alice)
	collector.observe(bob)
	collector.series.Store(idle, &userRequestSeries{count: 1, lastSeen: cutoff})

	samples := make(chan prometheus.Metric)
	go func() {
		defer close(samples)
		collector.Collect(samples)
	}()
	defer func() {
		for range samples {
		}
	}()

	// Leave at least one sample unread until the updates and expiry complete.
	select {
	case <-samples:
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not send its first sample")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		collector.observe(alice)
		collector.observe(bob)
		collector.observe(charlie)
		collector.expire(cutoff)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked scrape delayed updates or expiry")
	}
	_, found := collector.series.Load(idle)
	require.False(t, found)
	_, found = collector.series.Load(charlie)
	require.True(t, found)
}

func TestUserRequestCleanupSkipsBusySeries(t *testing.T) {
	collector := newUserRequestCollector()
	collector.enable(0)
	cutoff := time.Now().Add(-time.Hour)
	busy := userRequestLabels{user: "busy", cache: authCacheHit, authResult: "allowed"}
	idle := userRequestLabels{user: "idle", cache: authCacheHit, authResult: "allowed"}
	busySeries := &userRequestSeries{count: 1, lastSeen: cutoff}
	collector.series.Store(busy, busySeries)
	collector.series.Store(idle, &userRequestSeries{count: 1, lastSeen: cutoff})

	func() {
		busySeries.mu.Lock()
		defer busySeries.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			collector.expire(cutoff)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("a busy series blocked the cleanup pass")
		}

		_, found := collector.series.Load(idle)
		require.False(t, found)
		_, found = collector.series.Load(busy)
		require.True(t, found)
	}()

	collector.expire(cutoff)
	_, found := collector.series.Load(busy)
	require.False(t, found)
}

func TestPausedUserRequestCleanupAllowsOtherUpdates(t *testing.T) {
	metrics := NewMetrics(prometheus.NewRegistry())
	metrics.EnableUserRequestMetrics(3)
	collector := metrics.userRequests
	cutoff := time.Now().Add(-time.Hour)
	idle := userRequestLabels{user: "idle", cache: authCacheHit, authResult: "allowed"}
	active := userRequestLabels{user: "active", cache: authCacheHit, authResult: "allowed"}
	newUser := userRequestLabels{user: "new", cache: authCacheHit, authResult: "allowed"}
	collector.observe(idle)
	collector.observe(active)
	idleSeries, _ := collector.series.Load(idle)
	idleSeries.(*userRequestSeries).lastSeen = cutoff
	activeSeries, _ := collector.series.Load(active)
	activeSeries.(*userRequestSeries).lastSeen = time.Now().Add(time.Hour)

	paused := make(chan struct{})
	resume := make(chan struct{})
	collector.scanSeries = func(yield func(any, any) bool) {
		collector.series.Range(func(key, value any) bool {
			if key == idle {
				close(paused)
				<-resume
			}
			return yield(key, value)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		metrics.RunUserRequestSeriesCleanup(ctx, 10*time.Millisecond)
	}()
	defer func() {
		cancel()
		close(resume)
		<-cleanupDone
	}()

	select {
	case <-paused:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not reach the idle series")
	}

	updatesDone := make(chan struct{})
	go func() {
		defer close(updatesDone)
		metrics.observeUserRequest(authPermissionResult{login: active.user, reason: authReasonAuthorized}, active.cache)
		metrics.observeUserRequest(authPermissionResult{login: newUser.user, reason: authReasonAuthorized}, newUser.cache)
	}()
	select {
	case <-updatesDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup blocked updates to other users' series")
	}
	for labels, want := range map[userRequestLabels]uint64{active: 2, newUser: 1} {
		value, found := collector.series.Load(labels)
		require.True(t, found)
		require.Equal(t, want, value.(*userRequestSeries).count)
	}
}

func TestConcurrentUserRequestExpiryRetainsUpdates(t *testing.T) {
	collector := newUserRequestCollector()
	collector.enable(1)
	labels := userRequestLabels{user: "alice", cache: authCacheHit, authResult: "allowed"}
	cutoff := time.Now().Add(-time.Hour)
	collector.observe(labels)
	old, _ := collector.series.Load(labels)
	old.(*userRequestSeries).lastSeen = cutoff

	const workers, requestsPerWorker = 8, 100
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range requestsPerWorker {
				collector.observe(labels)
			}
		}()
	}
	close(start)
	collector.expire(cutoff)
	wg.Wait()

	value, found := collector.series.Load(labels)
	require.True(t, found)
	want := uint64(workers * requestsPerWorker)
	if value == old {
		want++
	}
	require.Equal(t, want, value.(*userRequestSeries).count)
	require.Zero(t, testutil.ToFloat64(collector.overflow))
}

func TestUserRequestLimitReleasesSlotAfterLastSeriesExpires(t *testing.T) {
	collector := newUserRequestCollector()
	collector.enable(1)
	aliceHit := userRequestLabels{user: "alice", cache: authCacheHit, authResult: "allowed"}
	aliceMiss := userRequestLabels{user: "alice", cache: authCacheMiss, authResult: authReasonPermissionDenied}
	bob := userRequestLabels{user: "bob", cache: authCacheMiss, authResult: authReasonPermissionDenied}
	collector.observe(aliceHit)
	collector.observe(aliceMiss)
	collector.observe(bob)
	require.Equal(t, 1.0, testutil.ToFloat64(collector.overflow))

	cutoff := time.Now().Add(-time.Hour)
	hit, found := collector.series.Load(aliceHit)
	require.True(t, found)
	hit.(*userRequestSeries).lastSeen = cutoff
	collector.expire(cutoff)

	collector.observe(bob)
	_, found = collector.series.Load(bob)
	require.False(t, found)
	require.Equal(t, 2.0, testutil.ToFloat64(collector.overflow))

	miss, found := collector.series.Load(aliceMiss)
	require.True(t, found)
	miss.(*userRequestSeries).lastSeen = cutoff
	collector.expire(cutoff)

	collector.observe(bob)
	series, found := collector.series.Load(bob)
	require.True(t, found)
	require.EqualValues(t, 1, series.(*userRequestSeries).count)
	require.Equal(t, 2.0, testutil.ToFloat64(collector.overflow))
}

func TestUserRequestLimitCapsConcurrentAdmissions(t *testing.T) {
	const maxUsers, users = 3, 32
	collector := newUserRequestCollector()
	collector.enable(maxUsers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			login := strconv.Itoa(i)
			collector.observe(userRequestLabels{user: login, cache: authCacheMiss, authResult: "allowed"})
			collector.observe(userRequestLabels{user: login, cache: authCacheHit, authResult: "allowed"})
		}()
	}
	close(start)
	wg.Wait()

	require.Len(t, collector.limit.Load().seriesByUser, maxUsers)
	for _, count := range collector.limit.Load().seriesByUser {
		require.Equal(t, 2, count)
	}
	require.Equal(t, float64(2*(users-maxUsers)), testutil.ToFloat64(collector.overflow))
}

func TestUserRequestLimitCapsScrapeDuringSlotReuse(t *testing.T) {
	registry := prometheus.NewRegistry()
	collector := newUserRequestCollector()
	registry.MustRegister(collector)
	collector.enable(1)

	aliceHit := userRequestLabels{user: "alice", cache: authCacheHit, authResult: "allowed"}
	aliceMiss := userRequestLabels{user: "alice", cache: authCacheMiss, authResult: "allowed"}
	bob := userRequestLabels{user: "bob", cache: authCacheMiss, authResult: "allowed"}
	cutoff := time.Now().Add(-time.Hour)
	for _, labels := range []userRequestLabels{aliceHit, aliceMiss} {
		collector.observe(labels)
		series, found := collector.series.Load(labels)
		require.True(t, found)
		series.(*userRequestSeries).lastSeen = cutoff
	}

	// Simulate a map iteration that also visits a new key inserted during the scrape.
	reused := false
	collector.scanSeries = func(yield func(any, any) bool) {
		collector.series.Range(yield)
		if !reused {
			reused = true
			collector.expire(cutoff)
			collector.observe(bob)
			collector.series.Range(yield)
		}
	}

	const name = "yt_task_proxy_user_requests_total"
	const metadata = `
# HELP yt_task_proxy_user_requests_total Task Proxy authorization requests by authenticated YTsaurus user, cache status, and authorization result.
# TYPE yt_task_proxy_user_requests_total counter
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(metadata+`yt_task_proxy_user_requests_total{auth_result="allowed",cache="hit",user="alice"} 1
yt_task_proxy_user_requests_total{auth_result="allowed",cache="miss",user="alice"} 1
`), name))
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(metadata+`yt_task_proxy_user_requests_total{auth_result="allowed",cache="miss",user="bob"} 1
`), name))
}
