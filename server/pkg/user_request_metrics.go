package pkg

import (
	"iter"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type userRequestLabels struct {
	user       string
	cache      authCacheStatus
	authResult string
}

type userRequestSeries struct {
	mu       sync.Mutex
	count    uint64
	lastSeen time.Time
	expired  bool
}

type userRequestCollector struct {
	desc       *prometheus.Desc
	series     sync.Map // userRequestLabels -> *userRequestSeries
	scanSeries iter.Seq2[any, any]
}

func newUserRequestCollector() *userRequestCollector {
	collector := &userRequestCollector{
		desc: prometheus.NewDesc(
			"yt_task_proxy_user_requests_total",
			"Task Proxy authorization requests by authenticated YTsaurus user, cache status, and authorization result.",
			[]string{"user", "cache", "auth_result"},
			nil,
		),
	}
	collector.scanSeries = collector.series.Range
	return collector
}

func (c *userRequestCollector) observe(labels userRequestLabels) {
	for {
		value, found := c.series.Load(labels)
		if !found {
			series := &userRequestSeries{count: 1, lastSeen: time.Now()}
			var loaded bool
			value, loaded = c.series.LoadOrStore(labels, series)
			if !loaded {
				return
			}
		}

		series := value.(*userRequestSeries)
		series.mu.Lock()
		if !series.expired {
			series.count++
			series.lastSeen = time.Now()
			series.mu.Unlock()
			return
		}
		// Expiration won the race. Look up or create its replacement.
		series.mu.Unlock()
	}
}

func (c *userRequestCollector) expire(cutoff time.Time) {
	for key, value := range c.scanSeries {
		series := value.(*userRequestSeries)
		if !series.mu.TryLock() {
			// A busy series can wait until the next cleanup pass.
			continue
		}
		if !series.expired && !series.lastSeen.After(cutoff) {
			series.expired = true
			c.series.CompareAndDelete(key, series)
		}
		series.mu.Unlock()
	}
}

func (c *userRequestCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *userRequestCollector) Collect(ch chan<- prometheus.Metric) {
	for key, value := range c.scanSeries {
		labels := key.(userRequestLabels)
		series := value.(*userRequestSeries)

		series.mu.Lock()
		count, expired := series.count, series.expired
		series.mu.Unlock()

		// A scrape can block while sending; release the series before exporting.
		if !expired {
			ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(count),
				labels.user, string(labels.cache), labels.authResult)
		}
	}
}
