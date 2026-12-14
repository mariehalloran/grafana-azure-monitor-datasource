package healthmodels

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/grafana-azure-monitor-datasource/pkg/azuremonitor/utils"
)

type signalDefinition struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	DataUnit    string `json:"dataUnit"`
}

type entitySignal struct {
	entity entityDefinition
	signal signalDefinition
}

type signalHistoryPoint struct {
	OccurredAt        time.Time `json:"occurredAt"`
	Value             *float64  `json:"value"`
	HealthState       string    `json:"healthState"`
	AdditionalContext string    `json:"additionalContext"`
}

func executeSignalHistoryQuery(ctx context.Context, query backend.DataQuery, modelID, entityName string, loadResources queryResourceLoader) (backend.DataResponse, error) {
	if query.TimeRange.From.IsZero() || query.TimeRange.To.IsZero() || !query.TimeRange.From.Before(query.TimeRange.To) {
		return backend.DataResponse{}, backend.DownstreamErrorf("Health Models requires a valid query time range")
	}
	resources, err := loadResources(modelID, query.TimeRange.To)
	if err != nil {
		return backend.DataResponse{}, err
	}
	entities, err := signalHistoryEntities(resources, entityName)
	if err != nil {
		return backend.DataResponse{}, err
	}
	snapshots, err := readEntities(ctx, entities, func(name string) entityResult {
		return readEntitySnapshot(ctx, resources.client, resources.endpoint, name, query.TimeRange.To)
	})
	if err != nil {
		return backend.DataResponse{}, err
	}
	if err := entityResultsError("snapshot", snapshots); err != nil {
		return backend.DataResponse{}, err
	}
	var signals []entitySignal
	for i, entity := range entities {
		discovered, err := discoverEntitySignals(entity, snapshots[i].Snapshot)
		if err != nil {
			return backend.DataResponse{}, err
		}
		for _, signal := range discovered {
			signals = append(signals, entitySignal{entity: entity, signal: signal})
		}
	}
	if len(signals) == 0 {
		frame := data.NewFrame(entityName)
		frame.RefID = query.RefID
		frame.Meta = &data.FrameMeta{
			PreferredVisualization:         data.VisTypeGraph,
			PreferredVisualizationPluginID: "stat",
		}
		frame.AppendNotices(data.Notice{Severity: data.NoticeSeverityInfo, Text: fmt.Sprintf("Entity %q and its descendants have no signals at the end of the selected time range.", entityName)})
		return backend.DataResponse{Frames: data.Frames{frame}}, nil
	}

	frames := make(data.Frames, len(signals))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxConcurrentReads)
	for i, signal := range signals {
		group.Go(func() error {
			points, err := readSignalHistory(groupCtx, resources.client, resources.endpoint, signal.entity.Name, signal.signal.Name, query.TimeRange)
			if err != nil {
				return fmt.Errorf("read history for entity %q signal %q: %w", signal.entity.Name, signal.signal.Name, err)
			}
			frames[i] = buildSignalHistoryFrame(query.RefID, signal.entity, signal.signal, points)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return backend.DataResponse{}, err
	}
	return backend.DataResponse{Frames: frames}, nil
}

func signalHistoryEntities(resources *queryResources, rootName string) ([]entityDefinition, error) {
	byName := make(map[string]entityDefinition, len(resources.entities))
	for _, entity := range resources.entities {
		byName[entity.Name] = entity
	}
	if _, exists := byName[rootName]; !exists {
		return nil, backend.DownstreamErrorf("entity %q does not belong to the selected Health Model at the end of the time range", rootName)
	}
	if err := resources.ensureRelationships(); err != nil {
		return nil, err
	}
	children := make(map[string][]string)
	for _, relationship := range resources.relationships {
		parent, child := relationship.Properties.ParentEntityName, relationship.Properties.ChildEntityName
		children[parent] = append(children[parent], child)
	}
	names := []string{rootName}
	seen := map[string]bool{rootName: true}
	entities := make([]entityDefinition, 0)
	for i := 0; i < len(names); i++ {
		name := names[i]
		entity, exists := byName[name]
		if !exists {
			return nil, backend.DownstreamErrorf("descendant entity %q referenced by Health Model relationships is missing at the end of the selected time range", name)
		}
		if entity.loadError != nil {
			return nil, entity.loadError
		}
		entities = append(entities, entity)
		for _, child := range children[name] {
			if !seen[child] {
				seen[child] = true
				names = append(names, child)
			}
		}
	}
	return entities, nil
}

func discoverEntitySignals(entity entityDefinition, snapshot entitySnapshot) ([]signalDefinition, error) {
	var metadata struct {
		Properties struct {
			SignalGroups map[string]struct {
				Signals []signalDefinition `json:"signals"`
			} `json:"signalGroups"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(entity.raw, &metadata); err != nil {
		return nil, backend.PluginError(fmt.Errorf("decode entity signal configuration: %w", err))
	}
	byName := make(map[string]signalDefinition)
	for _, group := range metadata.Properties.SignalGroups {
		for _, signal := range group.Signals {
			if !entityNamePattern.MatchString(signal.Name) {
				return nil, backend.DownstreamErrorf("entity %q contains an invalid signal name", entity.Name)
			}
			if _, exists := byName[signal.Name]; exists {
				return nil, backend.DownstreamErrorf("entity %q contains duplicate signal name %q", entity.Name, signal.Name)
			}
			byName[signal.Name] = signal
		}
	}
	// Diagnostic inputs also include service-managed signals such as Resource Health.
	for _, input := range snapshot.SignalInputs {
		if !entityNamePattern.MatchString(input.Name) {
			return nil, backend.DownstreamErrorf("entity %q reports an invalid signal input name", entity.Name)
		}
		if _, exists := byName[input.Name]; !exists {
			byName[input.Name] = signalDefinition{Name: input.Name}
		}
	}
	signals := make([]signalDefinition, 0, len(byName))
	for _, signal := range byName {
		signals = append(signals, signal)
	}
	sort.Slice(signals, func(i, j int) bool { return signals[i].Name < signals[j].Name })
	return signals, nil
}

func readSignalHistory(ctx context.Context, client *http.Client, endpoint *url.URL, entityName, signalName string, timeRange backend.TimeRange) ([]signalHistoryPoint, error) {
	params := url.Values{
		"api-version": {DataPlaneAPIVersion},
		"startAt":     {timeRange.From.UTC().Format(time.RFC3339Nano)},
		"endAt":       {timeRange.To.UTC().Format(time.RFC3339Nano)},
	}
	target, err := requestURL(endpoint.String(), "/api/entities/"+entityName+"/signals/"+signalName+"/history", params)
	if err != nil {
		return nil, backend.DownstreamError(err)
	}
	records, err := getPages(ctx, client, target)
	if err != nil {
		return nil, err
	}
	points := make([]signalHistoryPoint, 0, len(records))
	for _, raw := range records {
		var point signalHistoryPoint
		if err := json.Unmarshal(raw, &point); err != nil {
			return nil, backend.PluginError(fmt.Errorf("decode signal history: %w", err))
		}
		if point.OccurredAt.IsZero() || point.HealthState == "" {
			return nil, backend.DownstreamErrorf("signal history contains a malformed data point")
		}
		if !point.OccurredAt.Before(timeRange.From) && !point.OccurredAt.After(timeRange.To) {
			points = append(points, point)
		}
	}
	sort.SliceStable(points, func(i, j int) bool { return points[i].OccurredAt.Before(points[j].OccurredAt) })
	for i := 1; i < len(points); i++ {
		if points[i].OccurredAt.Equal(points[i-1].OccurredAt) {
			return nil, backend.DownstreamErrorf("signal history contains duplicate timestamps at %s", points[i].OccurredAt.UTC().Format(time.RFC3339Nano))
		}
	}
	return points, nil
}

func buildSignalHistoryFrame(refID string, entity entityDefinition, signal signalDefinition, points []signalHistoryPoint) *data.Frame {
	times := make([]time.Time, len(points))
	values := make([]*float64, len(points))
	hasNumericValue := false
	for i, point := range points {
		times[i], values[i] = point.OccurredAt.UTC(), point.Value
		hasNumericValue = hasNumericValue || point.Value != nil
	}
	label := signal.DisplayName
	if label == "" {
		label = signal.Name
	}
	value := data.NewField("value", data.Labels{"entityName": entity.Name, "signalName": signal.Name}, values)
	value.Config = &data.FieldConfig{
		DisplayNameFromDS: label,
		Unit:              utils.ToGrafanaUnit(signal.DataUnit),
		NoValue:           "No numeric value",
		Color:             map[string]any{"mode": "palette-classic"},
	}
	if len(points) > 0 {
		latest := points[len(points)-1]
		value.Config.Description = fmt.Sprintf("Latest sample: %s. Health: %s. %s", latest.OccurredAt.UTC().Format(time.RFC3339Nano), latest.HealthState, latest.AdditionalContext)
	}
	frame := data.NewFrame(entity.Name+"/"+signal.Name, data.NewField("time", nil, times), value)
	frame.RefID = refID
	frame.Meta = &data.FrameMeta{
		Type:                           data.FrameTypeTimeSeriesMulti,
		PreferredVisualization:         data.VisTypeGraph,
		PreferredVisualizationPluginID: "stat",
	}
	switch {
	case len(points) == 0:
		frame.AppendNotices(data.Notice{Severity: data.NoticeSeverityInfo, Text: fmt.Sprintf("Signal %q has no recorded samples in the selected time range.", label)})
	case !hasNumericValue:
		frame.AppendNotices(data.Notice{Severity: data.NoticeSeverityInfo, Text: fmt.Sprintf("Signal %q has health history but no numeric values in the selected time range.", label)})
	case points[len(points)-1].Value == nil:
		frame.AppendNotices(data.Notice{Severity: data.NoticeSeverityInfo, Text: fmt.Sprintf("The latest sample for signal %q has no numeric value. Use the Stat panel's Last calculation to preserve missing values.", label)})
	}
	return frame
}
