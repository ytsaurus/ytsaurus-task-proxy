package pkg

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestBlockedUserRequestScrapeAllowsUpdatesAndExpiry(t *testing.T) {
	collector := newUserRequestCollector()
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
	metrics.EnableUserRequestMetrics()
	collector := metrics.userRequests
	cutoff := time.Now().Add(-time.Hour)
	idle := userRequestLabels{user: "idle", cache: authCacheHit, authResult: "allowed"}
	active := userRequestLabels{user: "active", cache: authCacheHit, authResult: "allowed"}
	newUser := userRequestLabels{user: "new", cache: authCacheHit, authResult: "allowed"}
	collector.series.Store(idle, &userRequestSeries{count: 1, lastSeen: cutoff})
	collector.series.Store(active, &userRequestSeries{count: 1, lastSeen: time.Now().Add(time.Hour)})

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
	labels := userRequestLabels{user: "alice", cache: authCacheHit, authResult: "allowed"}
	cutoff := time.Now().Add(-time.Hour)
	old := &userRequestSeries{count: 1, lastSeen: cutoff}
	collector.series.Store(labels, old)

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
}
