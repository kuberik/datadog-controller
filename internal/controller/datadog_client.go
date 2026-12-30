/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV1"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV2"
)

const (
	datadogAPIKeyEnvVar    = "DATADOG_API_KEY"
	datadogAltAPIKeyEnvVar = "DD_API_KEY"
	datadogAppKeyEnvVar    = "DATADOG_APP_KEY"
	datadogAltAppKeyEnvVar = "DD_APP_KEY"
	datadogSiteEnvVar      = "DATADOG_SITE"
	datadogAltSiteEnvVar   = "DD_SITE"
	defaultDatadogSite     = "datadoghq.com"

	monitorListPageSize  = 1000
	incidentSearchPageSz = 100
)

var errDatadogNotConfigured = errors.New("datadog API credentials are not configured")

// datadogMonitorState is the part of a Datadog monitor a HealthCheck is evaluated on.
type datadogMonitorState struct {
	ID           int64
	Name         string
	Tags         []string
	OverallState string
	// Type is the Datadog monitor type ("metric alert", "service check", ...).
	Type string
	// Query is the monitor query.
	Query string
	// Critical is options.thresholds.critical, if set.
	Critical *float64
	// Priority is the monitor priority (1 high to 5 low), nil when unset.
	Priority *int64
	// Groups maps a group name (e.g. "env:prod,service:api") to its status.
	Groups map[string]string
	// GroupTimes is when each group last triggered (state.groups[].last_triggered_ts),
	// for the groups that report it. It is the error time of an alerting group.
	GroupTimes map[string]time.Time
}

// datadogIncident is an open Datadog incident matching a HealthCheck query.
type datadogIncident struct {
	PublicID int64
	Title    string
	// Severity is the incident severity ("SEV-1" ... "SEV-5", "UNKNOWN"), empty when unset.
	Severity string
	// Created is when the incident was created, nil when Datadog does not say.
	Created *time.Time
}

// datadogAPI is the subset of the Datadog API the HealthCheck classes use.
type datadogAPI interface {
	GetMonitor(ctx context.Context, id int64) (datadogMonitorState, error)
	ListMonitorsByTags(ctx context.Context, tags []string) ([]datadogMonitorState, error)
	SearchOpenIncidents(ctx context.Context, query string) ([]datadogIncident, error)
}

type datadogAPIClient struct {
	monitors  *datadogV1.MonitorsApi
	incidents *datadogV2.IncidentsApi
	metrics   *datadogV1.MetricsApi
	events    *datadogV2.EventsApi
	apiKey    string
	appKey    string
	site      string
}

// newDatadogAPIFromEnv builds a client from the controller environment, so one
// set of credentials serves every HealthCheck in the cluster.
func newDatadogAPIFromEnv() (datadogAPI, error) {
	apiKey := firstNonEmpty(os.Getenv(datadogAPIKeyEnvVar), os.Getenv(datadogAltAPIKeyEnvVar))
	appKey := firstNonEmpty(os.Getenv(datadogAppKeyEnvVar), os.Getenv(datadogAltAppKeyEnvVar))
	if apiKey == "" || appKey == "" {
		return nil, fmt.Errorf("%w: set %s and %s", errDatadogNotConfigured, datadogAltAPIKeyEnvVar, datadogAltAppKeyEnvVar)
	}
	site := firstNonEmpty(os.Getenv(datadogSiteEnvVar), os.Getenv(datadogAltSiteEnvVar), defaultDatadogSite)
	return newDatadogAPIClient(apiKey, appKey, site, nil), nil
}

// newDatadogAPIClient builds a client for the given site. servers overrides the
// Datadog API endpoints and is only set by tests.
func newDatadogAPIClient(apiKey, appKey, site string, servers datadog.ServerConfigurations) *datadogAPIClient {
	configuration := datadog.NewConfiguration()
	configuration.SetUnstableOperationEnabled("v2.SearchIncidents", true)
	configuration.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	if servers != nil {
		configuration.Servers = servers
	}
	apiClient := datadog.NewAPIClient(configuration)

	return &datadogAPIClient{
		monitors:  datadogV1.NewMonitorsApi(apiClient),
		incidents: datadogV2.NewIncidentsApi(apiClient),
		metrics:   datadogV1.NewMetricsApi(apiClient),
		events:    datadogV2.NewEventsApi(apiClient),
		apiKey:    apiKey,
		appKey:    appKey,
		site:      strings.TrimPrefix(strings.TrimPrefix(site, "https://"), "api."),
	}
}

func (c *datadogAPIClient) requestContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, datadog.ContextAPIKeys, map[string]datadog.APIKey{
		"apiKeyAuth": {Key: c.apiKey},
		"appKeyAuth": {Key: c.appKey},
	})
	return context.WithValue(ctx, datadog.ContextServerVariables, map[string]string{"site": c.site})
}

func (c *datadogAPIClient) GetMonitor(ctx context.Context, id int64) (datadogMonitorState, error) {
	monitor, _, err := c.monitors.GetMonitor(c.requestContext(ctx), id,
		*datadogV1.NewGetMonitorOptionalParameters().WithGroupStates("all"))
	if err != nil {
		return datadogMonitorState{}, fmt.Errorf("get monitor %d: %w", id, withResponseBody(err))
	}
	return toMonitorState(monitor), nil
}

func (c *datadogAPIClient) ListMonitorsByTags(ctx context.Context, tags []string) ([]datadogMonitorState, error) {
	var monitors []datadogMonitorState
	for page := int64(0); ; page++ {
		result, _, err := c.monitors.ListMonitors(c.requestContext(ctx), *datadogV1.NewListMonitorsOptionalParameters().
			WithMonitorTags(strings.Join(tags, ",")).
			WithGroupStates("all").
			WithPage(page).
			WithPageSize(monitorListPageSize))
		if err != nil {
			return nil, fmt.Errorf("list monitors with tags %v: %w", tags, withResponseBody(err))
		}
		for _, monitor := range result {
			monitors = append(monitors, toMonitorState(monitor))
		}
		if len(result) < monitorListPageSize {
			return monitors, nil
		}
	}
}

// QueryMetric evaluates a metric query over the trailing window.
func (c *datadogAPIClient) QueryMetric(ctx context.Context, query string, window time.Duration) ([]metricSeries, error) {
	to := time.Now()
	resp, _, err := c.metrics.QueryMetrics(c.requestContext(ctx), to.Add(-window).Unix(), to.Unix(), query)
	if err != nil {
		return nil, fmt.Errorf("query metric %q: %w", query, withResponseBody(err))
	}
	series := make([]metricSeries, 0, len(resp.Series))
	for _, s := range resp.Series {
		out := metricSeries{Tags: s.TagSet}
		if len(s.Unit) > 0 && s.Unit[0].Name != nil {
			out.Unit = *s.Unit[0].Name
		}
		for _, point := range s.Pointlist {
			if len(point) == 2 && point[1] != nil {
				out.Points = append(out.Points, *point[1])
			}
		}
		series = append(series, out)
	}
	return series, nil
}

func (c *datadogAPIClient) SearchOpenIncidents(ctx context.Context, query string) ([]datadogIncident, error) {
	// Incident search joins facets with AND and groups only a facet's values in
	// parentheses (severity:(SEV-1 OR SEV-2)); wrapping a whole facet expression
	// in parentheses is a 400.
	fullQuery := "state:(active OR stable) AND " + query
	var incidents []datadogIncident
	for offset := int64(0); ; offset += incidentSearchPageSz {
		result, _, err := c.incidents.SearchIncidents(c.requestContext(ctx), fullQuery,
			*datadogV2.NewSearchIncidentsOptionalParameters().WithPageSize(incidentSearchPageSz).WithPageOffset(offset))
		if err != nil {
			return nil, fmt.Errorf("search incidents %q: %w", fullQuery, withResponseBody(err))
		}
		attributes := result.Data.Attributes
		if attributes == nil {
			return incidents, nil
		}
		for _, incident := range attributes.Incidents {
			incidentAttributes := incident.Data.Attributes
			if incidentAttributes == nil {
				continue
			}
			incidents = append(incidents, datadogIncident{
				PublicID: incidentAttributes.GetPublicId(),
				Title:    incidentAttributes.Title,
				Severity: incidentSeverity(incidentAttributes),
				Created:  incidentAttributes.Created,
			})
		}
		if len(attributes.Incidents) < incidentSearchPageSz {
			return incidents, nil
		}
	}
}

// withResponseBody adds Datadog's response body to API errors, which otherwise
// only carry the HTTP status (e.g. "400 Bad Request" without the reason).
func withResponseBody(err error) error {
	var apiErr datadog.GenericOpenAPIError
	if errors.As(err, &apiErr) && len(apiErr.Body()) > 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(apiErr.Body())))
	}
	return err
}

func toMonitorState(monitor datadogV1.Monitor) datadogMonitorState {
	state := datadogMonitorState{
		ID:           monitor.GetId(),
		Name:         monitor.GetName(),
		Tags:         monitor.Tags,
		OverallState: string(monitor.GetOverallState()),
		Type:         string(monitor.GetType()),
		Query:        monitor.GetQuery(),
		Groups:       map[string]string{},
		GroupTimes:   map[string]time.Time{},
	}
	if priority, ok := monitor.GetPriorityOk(); ok && priority != nil {
		state.Priority = priority
	}
	if options, ok := monitor.GetOptionsOk(); ok && options != nil {
		if thresholds, ok := options.GetThresholdsOk(); ok && thresholds != nil {
			if critical, ok := thresholds.GetCriticalOk(); ok && critical != nil {
				state.Critical = critical
			}
		}
	}
	if monitor.State != nil {
		for name, group := range monitor.State.Groups {
			state.Groups[name] = string(group.GetStatus())
			if ts, ok := group.GetLastTriggeredTsOk(); ok && ts != nil && *ts > 0 {
				state.GroupTimes[name] = time.Unix(*ts, 0).UTC()
			}
		}
	}
	return state
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// incidentSeverity reads the incident's severity field ("SEV-1"), falling back
// to the legacy severity attribute.
func incidentSeverity(attributes *datadogV2.IncidentResponseAttributes) string {
	if field, ok := attributes.GetFields()["severity"]; ok && field.IncidentFieldAttributesSingleValue != nil {
		if value := field.IncidentFieldAttributesSingleValue.GetValue(); value != "" {
			return value
		}
	}
	if attributes.Severity != nil {
		return string(*attributes.Severity)
	}
	return ""
}
