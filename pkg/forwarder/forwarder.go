// Copyright Contributors to the Open Cluster Management project

package forwarder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/alertmanager/template"
)

// Alertmanager is an HTTP client that can send alerts to an alertmanager endpoint
type Alertmanager struct {
	logger         log.Logger
	endpoints      []*url.URL
	client         *http.Client
	timeout        time.Duration
	version        APIVersion
	forwardHeaders bool
}

// hopByHopHeaders are connection-level headers that must not be forwarded.
// Keys are lowercase so lookups can be case-insensitive.
var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"content-length":      {},
	"content-type":        {},
	"host":                {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailers":            {},
	"transfer-encoding":   {},
	"upgrade":             {},
	"x-request-id":        {},
}

// NewAlertmanager construct new Alertmanager client
func NewAlertmanager(l log.Logger, amcfg AlertmanagerConfig) (*Alertmanager, error) {
	client, err := createHTTPClient(amcfg.HTTPClientConfig, "alerts-collector")
	if err != nil {
		return nil, fmt.Errorf("failed to create http client for upstream alertmanager: %v", err)
	}

	// TODO(morvencao): support dynamic service discovery
	if reflect.DeepEqual(amcfg.EndpointsConfig, EndpointsConfig{}) || len(amcfg.EndpointsConfig.StaticAddresses) == 0 {
		return nil, fmt.Errorf("failed to get endpoint addresses")
	}

	applyAlertmanagerDefaults(&amcfg)

	var urls []*url.URL
	for _, addr := range amcfg.EndpointsConfig.StaticAddresses {
		urls = append(urls,
			&url.URL{
				Scheme: amcfg.EndpointsConfig.Scheme,
				Host:   addr,
				Path:   path.Join("/", amcfg.EndpointsConfig.PathPrefix),
			},
		)
	}

	return &Alertmanager{
		logger:         l,
		endpoints:      urls,
		client:         client,
		timeout:        time.Duration(amcfg.Timeout),
		version:        amcfg.APIVersion,
		forwardHeaders: amcfg.HTTPClientConfig.ForwardHeaders,
	}, nil
}

// postAlerts post the alert to upstream alertmanager
func (am *Alertmanager) postAlerts(ctx context.Context, u url.URL, r io.Reader, headers http.Header) error {
	req, err := http.NewRequest("POST", u.String(), r)
	if err != nil {
		return err
	}
	timeout := am.timeout
	// set defaut timeout 10s if the timeout for the alertmanager client is not set
	if int64(am.timeout) == 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req = req.WithContext(ctx)
	if am.forwardHeaders {
		copyRequestHeaders(req.Header, headers)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := am.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request to %q: %v", u.String(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	_ = level.Info(am.logger).Log("msg", "posted alerts", "url", u.String())

	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("bad response status %v from %q", resp.Status, u.String())
	}
	return nil
}

// copyRequestHeaders copies incoming webhook headers onto the outbound request,
// skipping hop-by-hop and body-framing headers.
func copyRequestHeaders(dst, src http.Header) {
	for key, values := range src {
		if _, skip := hopByHopHeaders[strings.ToLower(key)]; skip {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

// Forwarder forwards alerts to a dynamic set of upstream alertmanagers
type Forwarder struct {
	logger        log.Logger
	alertmanagers []*Alertmanager
	versions      []APIVersion
}

// NewForwarder returns a new forwarder
func NewForwarder(l log.Logger, amConfigFile string) (*Forwarder, error) {
	alertCfg, err := loadAlertingConfig(amConfigFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load configurations of upstream alertmanagers: %v", err)
	}

	if len(alertCfg.Alertmanagers) == 0 {
		_ = level.Info(l).Log("msg", "no alertmanager configured")
	}

	var alertmanagers []*Alertmanager
	for _, amcfg := range alertCfg.Alertmanagers {
		am, err := NewAlertmanager(l, amcfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create alertmanager client from configuration: %v", err)
		}
		alertmanagers = append(alertmanagers, am)
	}

	var (
		versions       []APIVersion
		versionPresent map[APIVersion]bool
	)
	for _, am := range alertmanagers {
		if _, found := versionPresent[am.version]; found {
			continue
		}
		versions = append(versions, am.version)
	}

	return &Forwarder{
		logger:        l,
		alertmanagers: alertmanagers,
		versions:      versions,
	}, nil
}

// Forward an alert batch to all given Alertmanager.
// When an Alertmanager has forward_headers enabled, headers from the incoming
// webhook request are copied onto the outbound Alertmanager request.
func (fwder *Forwarder) Forward(ctx context.Context, alerts template.Alerts, headers http.Header) error {
	if len(alerts) == 0 {
		_ = level.Warn(fwder.logger).Log("msg", "no alert to forward")
		return nil
	}

	payload := make(map[APIVersion][]byte)
	for _, version := range fwder.versions {
		var (
			b   []byte
			err error
		)
		switch version {
		case APIv1:
			if b, err = json.Marshal(alerts); err != nil {
				_ = level.Warn(fwder.logger).Log("msg", "encoding alerts for v1 API failed", "err", err)
				return err
			}
		case APIv2:
			if b, err = marshalPostableAlertsV2(alerts); err != nil {
				_ = level.Warn(fwder.logger).Log("msg", "encoding alerts for v2 API failed", "err", err)
				return err
			}
		}
		payload[version] = b
	}

	var (
		wg         sync.WaitGroup
		numSuccess atomic.Uint64
	)
	for _, am := range fwder.alertmanagers {
		for _, u := range am.endpoints {
			wg.Add(1)
			go func(am *Alertmanager, u url.URL) {
				defer wg.Done()

				_ = level.Debug(fwder.logger).Log("msg", "forward alerts", "alertmanager", u.Host, "numAlerts", len(alerts))
				u.Path = path.Join(u.Path, fmt.Sprintf("/api/%s/alerts", string(am.version)))

				if err := am.postAlerts(ctx, u, bytes.NewReader(payload[am.version]), headers); err != nil {
					_ = level.Warn(fwder.logger).Log(
						"msg", "forwarding alerts failed",
						"alertmanager", u.Host,
						"numAlerts", len(alerts),
						"err", err,
					)
					return
				}
				numSuccess.Add(1)
			}(am, *u)
		}
	}
	wg.Wait()

	if numSuccess.Load() > 0 {
		return nil
	}
	_ = level.Warn(fwder.logger).Log("msg", "failed to send alerts to all alertmanagers", "numAlerts", len(alerts))
	return fmt.Errorf("failed to send %d alerts to all alertmanagers", len(alerts))
}
