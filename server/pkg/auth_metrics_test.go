package pkg

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.ytsaurus.tech/yt/go/yt"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type userMetricsPermissionClient struct {
	yt.Client
}

func (userMetricsPermissionClient) CheckOperationPermission(_ context.Context, _ yt.OperationID, user string, _ yt.Permission, _ *yt.CheckOperationPermissionOptions) (*yt.CheckOperationPermissionResponse, error) {
	switch user {
	case "alice":
		resp := &yt.CheckOperationPermissionResponse{}
		resp.Action = "allow"
		return resp, nil
	case "bob":
		resp := &yt.CheckOperationPermissionResponse{}
		resp.Action = "deny"
		return resp, nil
	case "charlie":
		return nil, context.DeadlineExceeded
	default:
		return nil, grpcstatus.Error(codes.Unavailable, "permission backend unavailable")
	}
}

func TestAuthCheckCountsAuthenticatedUserRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cache       bool
		userMetrics bool
		maxUsers    int
		whoamiCalls int32
		wantSamples string
	}{
		{
			name:        "per-user metrics off by default",
			whoamiCalls: 10,
		},
		{
			name:        "without auth cache",
			userMetrics: true,
			whoamiCalls: 10,
			wantSamples: `yt_task_proxy_user_requests_total{auth_result="allowed",cache="disabled",user="alice"} 2
yt_task_proxy_user_requests_total{auth_result="permission_denied",cache="disabled",user="bob"} 2
yt_task_proxy_user_requests_total{auth_result="invalid_operation_id",cache="disabled",user="alice"} 2
yt_task_proxy_user_requests_total{auth_result="infra_context_deadline_exceeded",cache="disabled",user="charlie"} 2
yt_task_proxy_user_requests_total{auth_result="infra_grpc_unavailable",cache="disabled",user="diana"} 1
`,
		},
		{
			name:        "with per-user limit",
			userMetrics: true,
			maxUsers:    1,
			whoamiCalls: 10,
			wantSamples: `yt_task_proxy_user_requests_total{auth_result="allowed",cache="disabled",user="alice"} 2
yt_task_proxy_user_requests_total{auth_result="invalid_operation_id",cache="disabled",user="alice"} 2
`,
		},
		{
			name:        "with auth cache",
			cache:       true,
			userMetrics: true,
			whoamiCalls: 7,
			wantSamples: `yt_task_proxy_user_requests_total{auth_result="allowed",cache="hit",user="alice"} 1
yt_task_proxy_user_requests_total{auth_result="allowed",cache="miss",user="alice"} 1
yt_task_proxy_user_requests_total{auth_result="permission_denied",cache="hit",user="bob"} 1
yt_task_proxy_user_requests_total{auth_result="permission_denied",cache="miss",user="bob"} 1
yt_task_proxy_user_requests_total{auth_result="invalid_operation_id",cache="hit",user="alice"} 1
yt_task_proxy_user_requests_total{auth_result="invalid_operation_id",cache="miss",user="alice"} 1
yt_task_proxy_user_requests_total{auth_result="infra_context_deadline_exceeded",cache="miss",user="charlie"} 2
yt_task_proxy_user_requests_total{auth_result="infra_grpc_unavailable",cache="miss",user="diana"} 1
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var whoamiCalls atomic.Int32
			ytProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/auth/whoami" {
					t.Errorf("unexpected YT request: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}

				whoamiCalls.Add(1)
				switch r.Header.Get("Authorization") {
				case "OAuth fixture-a":
					_, _ = io.WriteString(w, `{"login":"alice"}`)
				case "OAuth fixture-b":
					_, _ = io.WriteString(w, `{"login":"bob"}`)
				case "OAuth fixture-c":
					_, _ = io.WriteString(w, `{"login":"charlie"}`)
				case "OAuth fixture-d":
					_, _ = io.WriteString(w, `{"login":"diana"}`)
				default:
					_, _ = io.WriteString(w, `{"login":""}`)
				}
			}))
			defer ytProxy.Close()

			registry := prometheus.NewRegistry()
			auth := CreateAuthServer(userMetricsPermissionClient{}, strings.TrimPrefix(ytProxy.URL, "http://"), DefaultYTLightRequestTimeout, &SimpleLogger{}, "", AuthCacheConfig{Enabled: tc.cache}, DefaultRoutingConfig())
			auth.metrics = NewMetrics(registry)
			if tc.userMetrics {
				auth.metrics.EnableUserRequestMetrics(tc.maxUsers)
			}
			auth.SetTasksData(map[string]Task{
				"task":    {operationID: "1-2-3-4", service: "ui"},
				"invalid": {operationID: "invalid", service: "ui"},
			}, nil)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, request := range []struct {
				host, path, credential string
				want                   *authv3.CheckResponse
			}{
				{"task", "/", "OAuth fixture-a", okResponse},
				{"task", "/", "OAuth fixture-a", okResponse},
				{"task", "/", "OAuth fixture-b", deniedResponse},
				{"task", "/", "OAuth fixture-b", deniedResponse},
				{"task", "/", "OAuth fixture-c", deniedResponse},
				{"task", "/", "OAuth fixture-c", deniedResponse},
				{"task", "/", "OAuth fixture-d", deniedResponse},
				{"invalid", "/", "OAuth fixture-a", deniedResponse},
				{"invalid", "/", "OAuth fixture-a", deniedResponse},
				{"task", "/", "OAuth unidentified", deniedResponse},
				{"task", "/", "", deniedResponse},
				{"task", "/static/image.png", "OAuth fixture-a", okResponse},
				{"unknown", "/", "OAuth fixture-a", deniedResponse},
			} {
				headers := map[string]string{"x-yt-user": "unverified"}
				if request.credential != "" {
					headers["authorization"] = request.credential
				}
				resp, err := auth.Check(ctx, &authv3.CheckRequest{Attributes: &authv3.AttributeContext{
					Request: &authv3.AttributeContext_Request{Http: &authv3.AttributeContext_HttpRequest{
						Host: request.host, Path: request.path, Headers: headers,
					}},
				}})
				require.NoError(t, err)
				require.Equal(t, request.want, resp)
			}

			require.Equal(t, tc.whoamiCalls, whoamiCalls.Load())
			require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(`
# HELP yt_task_proxy_auth_success_total Successful authorization outcomes grouped by reason.
# TYPE yt_task_proxy_auth_success_total counter
yt_task_proxy_auth_success_total{reason="authorized"} 2
yt_task_proxy_auth_success_total{reason="static_bypass"} 1
`), "yt_task_proxy_auth_success_total"))

			expected := ""
			if tc.wantSamples != "" {
				expected = `
# HELP yt_task_proxy_user_requests_total Task Proxy authorization requests by authenticated YTsaurus user, cache status, and authorization result.
# TYPE yt_task_proxy_user_requests_total counter
` + tc.wantSamples
			}
			require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected), "yt_task_proxy_user_requests_total"))
			if tc.maxUsers > 0 {
				require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(`
# HELP yt_task_proxy_user_requests_overflow_total Task Proxy authorization requests aggregated without a user label because the per-replica user limit was reached.
# TYPE yt_task_proxy_user_requests_overflow_total counter
yt_task_proxy_user_requests_overflow_total 5
`), "yt_task_proxy_user_requests_overflow_total"))
			}
		})
	}
}
