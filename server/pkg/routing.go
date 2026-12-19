package pkg

type RoutingConfig struct {
	HostnameEnabled bool `yson:"hostname"`
	HeadersEnabled  bool `yson:"headers"`
	PathEnabled     bool `yson:"path"`
}

func DefaultRoutingConfig() RoutingConfig {
	return RoutingConfig{HostnameEnabled: true, HeadersEnabled: true, PathEnabled: true}
}
