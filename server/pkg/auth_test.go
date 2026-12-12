package pkg

import (
	"context"
	"net/http"
	"testing"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"go.ytsaurus.tech/yt/go/yt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindTaskByRequest(t *testing.T) {
	// Setup test data
	task1 := Task{
		operationID: "op-123",
		taskName:    "worker",
		service:     "api",
	}
	task1Hash := task1.Hash()

	task2 := Task{
		operationID:    "op-456",
		operationAlias: "myalias",
		taskName:       "master",
		service:        "ui",
	}
	task2Hash := task2.Hash()

	task3 := Task{
		operationID: "op-789",
		taskName:    "executor",
		service:     "grpc",
	}
	task3Hash := task3.Hash()

	hashToTasks := map[string]Task{
		task1Hash: task1,
		task2Hash: task2,
		task3Hash: task3,
	}

	operationAliasToID := map[string]string{
		"myalias":      "op-456",
		"anotheralias": "op-999",
	}

	server := CreateAuthServer(nil, "", DefaultYTLightRequestTimeout, &SimpleLogger{}, "", AuthCacheConfig{}, DefaultRoutingConfig())
	server.SetTasksData(hashToTasks, operationAliasToID)

	tests := []struct {
		name       string
		host       string
		headers    map[string]string
		expectedID string
		errorMsg   string
	}{
		// Source 1: Direct hash from x-yt-taskproxy-id header
		{
			name: "hash from header - valid task",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-id": task1Hash,
			},
			expectedID: task1.operationID,
		},
		{
			name: "hash from header - invalid hash",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-id": "nonexistent",
			},
			errorMsg: "no entry for hash \"nonexistent\" in tasks registry",
		},
		{
			name: "hash from header - empty hash",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-id": "",
			},
			errorMsg: "no entry for hash \"\" in tasks registry",
		},
		{
			name: "hash from header - header takes precedence over host",
			host: task3Hash + ".example.com",
			headers: map[string]string{
				"x-yt-taskproxy-id": task1Hash,
			},
			expectedID: task1.operationID,
		},

		// Source 2: (operation-id, task-name, service) headers
		{
			name: "operation-id headers - valid task",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-id": task1.operationID,
				"x-yt-taskproxy-task-name":    task1.taskName,
				"x-yt-taskproxy-service":      task1.service,
			},
			expectedID: task1.operationID,
		},
		{
			name: "operation-id headers - unknown task",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-id": "op-unknown",
				"x-yt-taskproxy-task-name":    "worker",
				"x-yt-taskproxy-service":      "api",
			},
			errorMsg: "no entry for hash",
		},
		{
			name: "operation-id headers - takes precedence over host",
			host: task3Hash + ".example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-id": task1.operationID,
				"x-yt-taskproxy-task-name":    task1.taskName,
				"x-yt-taskproxy-service":      task1.service,
			},
			expectedID: task1.operationID,
		},
		{
			name: "operation-id headers - id header takes precedence over operation-id headers",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-id":           task1Hash,
				"x-yt-taskproxy-operation-id": task3.operationID,
				"x-yt-taskproxy-task-name":    task3.taskName,
				"x-yt-taskproxy-service":      task3.service,
			},
			expectedID: task1.operationID,
		},

		// Source 3: (operation-alias, task-name, service) headers
		{
			name: "operation-alias headers - valid alias",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-alias": task2.operationAlias,
				"x-yt-taskproxy-task-name":       task2.taskName,
				"x-yt-taskproxy-service":         task2.service,
			},
			expectedID: task2.operationID,
		},
		{
			name: "operation-alias headers - unknown alias",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-alias": "unknownalias",
				"x-yt-taskproxy-task-name":       "worker",
				"x-yt-taskproxy-service":         "api",
			},
			errorMsg: "operation by alias \"unknownalias\" from header was not found",
		},
		{
			name: "operation-alias headers - takes precedence over host",
			host: task3Hash + ".example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-alias": task2.operationAlias,
				"x-yt-taskproxy-task-name":       task2.taskName,
				"x-yt-taskproxy-service":         task2.service,
			},
			expectedID: task2.operationID,
		},
		{
			name: "operation-alias headers - operation-id headers take precedence",
			host: "ignored.example.com",
			headers: map[string]string{
				"x-yt-taskproxy-operation-id":    task1.operationID,
				"x-yt-taskproxy-operation-alias": task2.operationAlias,
				"x-yt-taskproxy-task-name":       task1.taskName,
				"x-yt-taskproxy-service":         task1.service,
			},
			expectedID: task1.operationID,
		},

		// Source 4: Alias-based subdomain (format: alias-taskname-service)
		{
			name: "alias subdomain - valid alias",
			host: "myalias-master-ui.example.com",
			headers: map[string]string{
				"other-header": "value",
			},
			expectedID: task2.operationID,
		},
		{
			name:     "alias subdomain - unknown alias",
			host:     "unknownalias-master-ui.example.com",
			errorMsg: "operation by alias \"unknownalias\" from subdomain was not found",
		},
		{
			name:     "alias subdomain - valid alias but task not found",
			host:     "anotheralias-worker-api.example.com",
			errorMsg: "no entry for hash",
		},
		{
			name:       "alias subdomain - with port",
			host:       "myalias-master-ui.example.com:8080",
			expectedID: task2.operationID,
		},

		// Source 5: Direct hash from subdomain (fallback)
		{
			name:       "direct hash subdomain - valid hash",
			host:       task1Hash + ".example.com",
			expectedID: task1.operationID,
		},
		{
			name:     "direct hash subdomain - invalid hash",
			host:     "badhash.example.com",
			errorMsg: "no entry for hash \"badhash\" in tasks registry",
		},
		{
			name:       "direct hash subdomain - single part (no dots)",
			host:       task3Hash,
			expectedID: task3.operationID,
		},

		// Misc errors
		{
			name:     "invalid alias domain format",
			host:     "part1-part2.example.com",
			errorMsg: "no entry for hash \"part1-part2\" in tasks registry",
		},
		{
			name: "empty host with other headers",
			headers: map[string]string{
				"authorization": "Bearer token",
			},
			errorMsg: "authority (host) or x-yt-taskproxy-id headers are missing in request",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := tt.headers
			if headers == nil {
				headers = map[string]string{}
			}
			task, err := server.findTaskByRequest(tt.host, headers)

			if tt.errorMsg != "" {
				require.ErrorContains(t, err, tt.errorMsg)
				assert.Nil(t, task)
			} else {
				require.NoError(t, err)
				require.NotNil(t, task)
				assert.Equal(t, tt.expectedID, task.operationID)
			}
		})
	}
}

func TestFindTaskByRequestDisabledRoutingModes(t *testing.T) {
	task := Task{operationID: "op-123", taskName: "worker", service: "api"}
	hash := task.Hash()
	host := getTaskHashDomain(hash, "example.com")

	hostnameOnly := CreateAuthServer(nil, "", DefaultYTLightRequestTimeout, &SimpleLogger{}, "", AuthCacheConfig{}, RoutingConfig{HostnameEnabled: true})
	hostnameOnly.SetTasksData(map[string]Task{hash: task}, nil)
	got, err := hostnameOnly.findTaskByRequest(host, map[string]string{idRouterHeaderName: "unknown"})
	require.NoError(t, err)
	require.Equal(t, &task, got)
	_, err = hostnameOnly.findTaskByRequest("example.com", map[string]string{idRouterHeaderName: hash})
	require.Error(t, err)

	headersOnly := CreateAuthServer(nil, "", DefaultYTLightRequestTimeout, &SimpleLogger{}, "", AuthCacheConfig{}, RoutingConfig{HeadersEnabled: true})
	headersOnly.SetTasksData(map[string]Task{hash: task}, nil)
	_, err = headersOnly.findTaskByRequest(host, nil)
	require.Error(t, err)
	got, err = headersOnly.findTaskByRequest(host, map[string]string{idRouterHeaderName: hash})
	require.NoError(t, err)
	require.Equal(t, &task, got)
}

func TestCheckPathRoute(t *testing.T) {
	server := CreateAuthServer(nil, "", DefaultYTLightRequestTimeout, &SimpleLogger{}, "yt-test-cookie", AuthCacheConfig{
		Enabled: true, TTLSeconds: 60, Capacity: 10, MaxConcurrentBackendRequests: 1,
	}, DefaultRoutingConfig())
	ctx := context.Background()
	key := authCacheKey{
		credentials: credentialsKey(&yt.TokenCredentials{Token: "test-token"}),
		operationID: "1-2-3-4",
	}
	_, _, err := server.cache.GetOrLoad(ctx, key, func(context.Context) (authPermissionResult, error) {
		return authPermissionResult{login: "test-user", reason: authReasonAuthorized}, nil
	})
	require.NoError(t, err)

	headers := map[string]string{"authorization": "OAuth test-token"}
	req := &authv3.CheckRequest{Attributes: &authv3.AttributeContext{
		ContextExtensions: map[string]string{pathOperationIDContextKey: key.operationID},
		Request: &authv3.AttributeContext_Request{
			Http: &authv3.AttributeContext_HttpRequest{
				Host: "example.com", Path: "/tasks/alias/alias/worker/api/", Headers: headers,
			},
		},
	}}

	resp, err := server.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, okResponse, resp)

	pathDisabled := CreateAuthServer(nil, "", DefaultYTLightRequestTimeout, &SimpleLogger{}, "", AuthCacheConfig{}, RoutingConfig{HostnameEnabled: true, HeadersEnabled: true})
	resp, err = pathDisabled.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, deniedResponse, resp)

	headers[idRouterHeaderName] = "different-task"
	resp, err = server.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, okResponse, resp)

	delete(headers, "authorization")
	resp, err = server.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, deniedResponse, resp)

	headers["cookie"] = "yt-test-cookie=test-cookie"
	cookieKey := authCacheKey{
		credentials: credentialsKey(&yt.CookieCredentials{Cookie: &http.Cookie{
			Name: "yt-test-cookie", Value: "test-cookie",
		}}),
		operationID: key.operationID,
	}
	_, _, err = server.cache.GetOrLoad(ctx, cookieKey, func(context.Context) (authPermissionResult, error) {
		return authPermissionResult{login: "test-user", reason: authReasonAuthorized}, nil
	})
	require.NoError(t, err)
	resp, err = server.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, okResponse, resp)

	task := Task{operationID: key.operationID, taskName: "worker", service: "api"}
	hash := task.Hash()
	server.SetTasksData(map[string]Task{hash: task}, nil)
	req.Attributes.ContextExtensions = nil
	headers[idRouterHeaderName] = hash
	resp, err = server.Check(ctx, req)
	require.NoError(t, err)
	require.Equal(t, okResponse, resp)
}
