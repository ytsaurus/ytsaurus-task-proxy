package pkg

type RoutingConfig struct {
	HostnameEnabled bool
	HeadersEnabled  bool
	PathEnabled     bool
}

func DefaultRoutingConfig() RoutingConfig {
	return RoutingConfig{HostnameEnabled: true, HeadersEnabled: true, PathEnabled: true}
}
