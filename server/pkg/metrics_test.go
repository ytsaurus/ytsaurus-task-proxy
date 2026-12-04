package pkg

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestMetricsHandler(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	metrics.EnableUserRequestMetrics(0)

	metrics.ObserveAuthSuccess(authReasonAuthorized)
	metrics.ObserveAuthFailure(authReasonPermissionDenied, nil)
	metrics.ObserveAuthYTError("permission_check", context.DeadlineExceeded)
	metrics.ObserveAuthFailure(authReasonTaskLookup, nil)
	metrics.observeUserRequest(authPermissionResult{login: "alice", reason: authReasonAuthorized}, authCacheHit)
	metrics.observeUserRequest(authPermissionResult{login: "alice", reason: authReasonAuthorized}, authCacheHit)
	metrics.ObserveAuthCacheHit()
	metrics.ObserveAuthCacheMiss()
	metrics.IncAuthCacheEntries()
	metrics.IncAuthCacheInflightBackendRequests()
	metrics.IncAuthCacheWaitingRequests()
	metrics.ObserveDiscoverySuccess("updated")
	metrics.ObserveDiscoverySuccess("no_changes")
	metrics.ObserveDiscoveryFailure("discovery", nil)
	metrics.ObserveDiscoveryFailure("update", context.DeadlineExceeded)
	metrics.ObserveYTError("list_operations", grpcstatus.Error(codes.Unavailable, "backend unavailable"))
	metrics.ObserveYTDuration("whoami", 75*time.Millisecond)
	metrics.ObserveYTDuration("list_operations", 250*time.Millisecond)

	req := httptest.NewRequest(http.MethodGet, "/metrics/prometheus", nil)
	rec := httptest.NewRecorder()

	NewMetricsHandler(registry).ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	require.NotContains(t, body, "yt_task_proxy_user_requests_overflow_total")
	require.Contains(t, body, `yt_task_proxy_user_requests_total{auth_result="allowed",cache="hit",user="alice"} 2`)
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_success_total{reason="authorized"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="permission_denied"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="infra_context_deadline_exceeded"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_errors_total{stage="task_lookup"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_errors_total{stage="permission_check"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_infra_errors_total{grpc_code="none",kind="context_deadline_exceeded",stage="permission_check"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_cache_hits_total 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_cache_misses_total 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_cache_entries 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_cache_inflight_backend_requests 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_cache_waiting_requests 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_success_total{reason="updated"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_success_total{reason="no_changes"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="discovery"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="infra_context_deadline_exceeded"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_errors_total{stage="discovery"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_errors_total{stage="update"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_infra_errors_total{grpc_code="none",kind="context_deadline_exceeded",stage="update"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_ytsaurus_request_errors_total{grpc_code="unavailable",kind="grpc_unavailable",request="list_operations"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_ytsaurus_request_duration_seconds_bucket{request="whoami",le="0.1"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_ytsaurus_request_duration_seconds_count{request="whoami"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_ytsaurus_request_duration_seconds_bucket{request="list_operations",le="0.3"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_ytsaurus_request_duration_seconds_count{request="list_operations"} 1`))
}

func TestUserRequestSeriesExpiry(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	metrics.EnableUserRequestMetrics(0)
	allowed := authPermissionResult{login: "alice", reason: authReasonAuthorized}
	denied := authPermissionResult{login: "alice", reason: authReasonPermissionDenied}
	metrics.observeUserRequest(allowed, authCacheHit)
	metrics.observeUserRequest(denied, authCacheMiss)

	cutoff := time.Now().Add(-time.Hour)
	metrics.userRequests.series.Range(func(_, value any) bool {
		value.(*userRequestSeries).lastSeen = cutoff
		return true
	})

	// Requests refresh only the series for the observed cache status and outcome.
	metrics.observeUserRequest(allowed, authCacheHit)
	metrics.userRequests.expire(cutoff)

	scrape := func() string {
		req := httptest.NewRequest(http.MethodGet, "/metrics/prometheus", nil)
		rec := httptest.NewRecorder()
		NewMetricsHandler(registry).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	const allowedSample = `yt_task_proxy_user_requests_total{auth_result="allowed",cache="hit",user="alice"}`
	const deniedSample = `yt_task_proxy_user_requests_total{auth_result="permission_denied",cache="miss",user="alice"}`
	body := scrape()
	require.Contains(t, body, allowedSample+" 2\n")
	require.NotContains(t, body, deniedSample)
	_, expiredSeriesExists := metrics.userRequests.series.Load(userRequestLabels{
		user: "alice", cache: authCacheMiss, authResult: authReasonPermissionDenied,
	})
	require.False(t, expiredSeriesExists)

	metrics.observeUserRequest(denied, authCacheMiss)
	body = scrape()
	require.Contains(t, body, allowedSample+" 2\n")
	require.Contains(t, body, deniedSample+" 1\n")
}

func TestUserRequestSeriesCleanupDuringIdle(t *testing.T) {
	metrics := NewMetrics(prometheus.NewRegistry())
	metrics.EnableUserRequestMetrics(0)
	metrics.observeUserRequest(authPermissionResult{login: "alice", reason: authReasonAuthorized}, authCacheHit)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		metrics.RunUserRequestSeriesCleanup(ctx, 10*time.Millisecond)
	}()
	defer func() {
		cancel()
		<-done
	}()

	require.Eventually(t, func() bool {
		_, found := metrics.userRequests.series.Load(userRequestLabels{
			user: "alice", cache: authCacheHit, authResult: "allowed",
		})
		return !found
	}, time.Second, 5*time.Millisecond)
}

func TestObserveAuthFailureInfrastructureClassification(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	require.Equal(t, "infra_context_canceled", metrics.ObserveAuthYTError("whoami", errors.Join(context.Canceled, errors.New("request canceled"))))
	require.Equal(t, "infra_connection_timeout", metrics.ObserveAuthYTError("permission_check", &net.DNSError{IsTimeout: true, Err: "i/o timeout"}))
	require.Equal(t, "infra_grpc_deadline_exceeded", metrics.ObserveAuthYTError("permission_check", grpcstatus.Error(codes.DeadlineExceeded, "deadline exceeded")))
	require.Equal(t, "infra_grpc_unavailable", metrics.ObserveAuthYTError("permission_check", grpcstatus.Error(codes.Unavailable, "connection refused")))

	req := httptest.NewRequest(http.MethodGet, "/metrics/prometheus", nil)
	rec := httptest.NewRecorder()
	NewMetricsHandler(registry).ServeHTTP(rec, req)

	body := rec.Body.String()
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="infra_context_canceled"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="infra_connection_timeout"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="infra_grpc_deadline_exceeded"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_failed_total{reason="infra_grpc_unavailable"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_infra_errors_total{grpc_code="none",kind="context_canceled",stage="whoami"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_infra_errors_total{grpc_code="none",kind="connection_timeout",stage="permission_check"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_infra_errors_total{grpc_code="deadline_exceeded",kind="grpc_deadline_exceeded",stage="permission_check"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_auth_infra_errors_total{grpc_code="unavailable",kind="grpc_unavailable",stage="permission_check"} 1`))
}

func TestObserveDiscoveryFailureInfrastructureClassification(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	require.Equal(t, "infra_context_canceled", metrics.ObserveDiscoveryFailure("discovery", errors.Join(context.Canceled, errors.New("request canceled"))))
	require.Equal(t, "infra_connection_timeout", metrics.ObserveDiscoveryFailure("discovery", &net.DNSError{IsTimeout: true, Err: "i/o timeout"}))
	require.Equal(t, "infra_grpc_deadline_exceeded", metrics.ObserveDiscoveryFailure("update", grpcstatus.Error(codes.DeadlineExceeded, "deadline exceeded")))
	require.Equal(t, "infra_grpc_unavailable", metrics.ObserveDiscoveryFailure("update", grpcstatus.Error(codes.Unavailable, "connection refused")))

	req := httptest.NewRequest(http.MethodGet, "/metrics/prometheus", nil)
	rec := httptest.NewRecorder()
	NewMetricsHandler(registry).ServeHTTP(rec, req)

	body := rec.Body.String()
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="infra_context_canceled"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="infra_connection_timeout"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="infra_grpc_deadline_exceeded"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_failed_total{reason="infra_grpc_unavailable"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_infra_errors_total{grpc_code="none",kind="context_canceled",stage="discovery"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_infra_errors_total{grpc_code="none",kind="connection_timeout",stage="discovery"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_infra_errors_total{grpc_code="deadline_exceeded",kind="grpc_deadline_exceeded",stage="update"} 1`))
	require.True(t, strings.Contains(body, `yt_task_proxy_discovery_infra_errors_total{grpc_code="unavailable",kind="grpc_unavailable",stage="update"} 1`))
}
