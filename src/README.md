# Azure Monitor data source - native plugin

Grafana ships with **built in** support for Azure Monitor. You just have to add it as a data source and you will be ready to build dashboards for your Azure Monitor metrics.

Read more about it here:

[https://grafana.com/docs/grafana/latest/datasources/azuremonitor/](https://grafana.com/docs/grafana/latest/datasources/azuremonitor/)

## Entity signal history

When Azure Monitor Health Models is enabled, select **Health Models** as the service,
choose a subscription and Health Model, then select **Entity Signal History** and an
entity. The query follows parent-to-child Health Model relationships to include
the selected entity and all its descendants at the end of the dashboard time
range. It retrieves each entity's configured signals and diagnostic signal inputs,
and follows every history page for each signal within that range. Shared
descendants are queried only once, and unrelated entities are excluded.

Use the **Stat** visualization with **Show: Calculate**, **Calculation: Last**, and
**Graph mode: Area** to show one value and sparkline per signal. Labels show only
the signal's display name (or its name when no display name is configured); the
owning entity remains in the series metadata and unique frame identifier. Each
signal retains its own unit from the entity's `dataUnit` metadata, so percentages,
counts, and durations can appear together without conversion or normalization.
Signals without unit metadata are left unformatted. Missing numeric values are
preserved as null, not zero; signals with no samples or only health-state history
produce an informational notice.

Changing the subscription or Health Model clears the selected entity. Entity names
can also use dashboard variables. Signals deleted before the range end are not
discovered by this query. The existing per-operation pagination limit still applies;
exceeding it returns an error rather than silently truncating history.
