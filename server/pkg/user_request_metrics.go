package pkg

import (
	"iter"
	"sync"
	"sync/atomic"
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

type userRequestLimit struct {
	maxUsers     int
	mu           sync.Mutex
	seriesByUser map[string]int
}

type userRequestCollector struct {
	desc       *prometheus.Desc
	series     sync.Map // userRequestLabels -> *userRequestSeries
	scanSeries iter.Seq2[any, any]
	limit      atomic.Pointer[userRequestLimit] // nil until collection is enabled
	overflow   prometheus.Counter
}

func newUserRequestCollector() *userRequestCollector {
	collector := &userRequestCollector{
		desc: prometheus.NewDesc(
			"yt_task_proxy_user_requests_total",
			"Task Proxy authorization requests by authenticated YTsaurus user, cache status, and authorization result.",
			[]string{"user", "cache", "auth_result"},
			nil,
		),
		overflow: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "yt_task_proxy_user_requests_overflow_total",
			Help: "Task Proxy authorization requests aggregated without a user label because the per-replica user limit was reached.",
		}),
	}
	collector.scanSeries = collector.series.Range
	return collector
}

func (c *userRequestCollector) enable(maxUsers int) {
	c.limit.CompareAndSwap(nil, &userRequestLimit{
		maxUsers:     maxUsers,
		seriesByUser: make(map[string]int),
	})
}

func (c *userRequestCollector) observe(labels userRequestLabels) {
	limit := c.limit.Load()
	if limit == nil {
		return
	}

	for {
		value, found := c.series.Load(labels)
		var series *userRequestSeries
		if !found {
			series = c.recordNewSeries(labels, limit)
			if series == nil {
				return
			}
		} else {
			series = value.(*userRequestSeries)
		}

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

// recordNewSeries counts a request for a new series or in overflow.
// If the series already exists, it returns it for the caller to update.
func (c *userRequestCollector) recordNewSeries(labels userRequestLabels, limit *userRequestLimit) *userRequestSeries {
	if limit.maxUsers > 0 {
		limit.mu.Lock()
		defer limit.mu.Unlock()
		if limit.seriesByUser[labels.user] == 0 && len(limit.seriesByUser) >= limit.maxUsers {
			c.overflow.Inc()
			return nil
		}
	}

	value, loaded := c.series.LoadOrStore(labels, &userRequestSeries{count: 1, lastSeen: time.Now()})
	if loaded {
		return value.(*userRequestSeries)
	}
	if limit.maxUsers > 0 {
		limit.seriesByUser[labels.user]++
	}
	return nil
}

func (c *userRequestCollector) expire(cutoff time.Time) {
	limit := c.limit.Load()
	if limit == nil {
		return
	}

	for key, value := range c.scanSeries {
		series := value.(*userRequestSeries)
		if !series.mu.TryLock() {
			// A busy series can wait until the next cleanup pass.
			continue
		}
		if !series.expired && !series.lastSeen.After(cutoff) {
			series.expired = true
			c.removeSeries(key.(userRequestLabels), series, limit)
		}
		series.mu.Unlock()
	}
}

func (c *userRequestCollector) removeSeries(labels userRequestLabels, series *userRequestSeries, limit *userRequestLimit) {
	if limit.maxUsers > 0 {
		limit.mu.Lock()
		defer limit.mu.Unlock()
	}
	if c.series.CompareAndDelete(labels, series) && limit.maxUsers > 0 {
		limit.seriesByUser[labels.user]--
		if limit.seriesByUser[labels.user] == 0 {
			delete(limit.seriesByUser, labels.user)
		}
	}
}

func (c *userRequestCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
	c.overflow.Describe(ch)
}

func (c *userRequestCollector) Collect(ch chan<- prometheus.Metric) {
	limit := c.limit.Load()
	var scrapedUsers map[string]struct{}
	if limit != nil && limit.maxUsers > 0 {
		scrapedUsers = make(map[string]struct{})
		c.overflow.Collect(ch)
	}
	for key, value := range c.scanSeries {
		labels := key.(userRequestLabels)
		series := value.(*userRequestSeries)

		series.mu.Lock()
		count, expired := series.count, series.expired
		series.mu.Unlock()

		if expired {
			continue
		}
		// Remember emitted users because an expired user's slot may be reused during the scrape.
		if scrapedUsers != nil {
			if _, seen := scrapedUsers[labels.user]; !seen {
				if len(scrapedUsers) == limit.maxUsers {
					continue
				}
				scrapedUsers[labels.user] = struct{}{}
			}
		}
		// A scrape can block while sending; release the series before exporting.
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(count),
			labels.user, string(labels.cache), labels.authResult)
	}
}
