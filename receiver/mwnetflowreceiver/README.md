# NetFlow Receiver (mwnetflow)

| Status    |                  |
| --------- | ---------------- |
| Stability | alpha: logs      |
| Type      | `mwnetflow`      |

Receives NetFlow v5, NetFlow v9, IPFIX and sFlow v5, **merges the flow records
per flow key over a flush interval**, and sends each merged flow as one log
record.

## Why this exists

The upstream [`netflowreceiver`](../netflowreceiver) sends one log record per
raw flow record. A router exporting 50,000 flows per second becomes 50,000 log
records per second, most of them for the same few conversations.

This receiver does what the Datadog agent does before sending:

| Step | What it does | Example |
| --- | --- | --- |
| Merge per key | All records with the same key in one flush interval become one record: bytes and packets are added, the earliest start and latest end are kept, TCP flags are OR'ed | 300 records of `10.0.0.5:51234 -> 10.0.0.9:443` in 5 min become 1 |
| Port rollup | When one side of an address pair talks to `port_rollup_threshold` (10) different ports of the other side, that other side's port becomes `-1` | a client opening 1,000 connections to `:443` from 1,000 ports gives about 10 records, not 1,000 |
| Top-N (optional) | Keep only the biggest N flows per interval | `max_flows_per_flush_interval: 1000` |

Decoding uses goflow2 v2, like the upstream receiver. The merge logic is
adapted from the Datadog agent's `comp/netflow` (see [NOTICE](./NOTICE)).

Merging happens in the receiver, before log records are made, so the pipeline
only carries merged flows.

## Configuration

```yaml
receivers:
  mwnetflow:
    namespace: default
    listeners:
      - scheme: netflow   # NetFlow v5, v9 and IPFIX on one port
        port: 2055
      - scheme: sflow
        port: 6343
    aggregation:
      flush_interval: 5m
```

| Field | Default | Description |
| --- | --- | --- |
| `namespace` | `default` | Part of each exporter's device ID, `<namespace>:<exporter ip>`. This is the same `host.id` the `mwsnmp` receiver gives the device, so flows can be joined to its name and interfaces. Use the same namespace in both receivers. |
| `listeners[].scheme` | — | `netflow` (v5, v9, IPFIX) or `sflow`. |
| `listeners[].hostname` | all addresses | Address to bind. |
| `listeners[].port` | `2055` netflow, `6343` sflow | UDP port. |
| `listeners[].sockets` / `workers` / `queue_size` | `1` / `2` / `1000` | goflow2 listener settings, as in the upstream receiver. Raise `sockets` and `workers` for high rates. |
| `listeners[].namespace` | `namespace` | Per-listener override. |
| `aggregation.flush_interval` | `5m` | How often each flow key is sent. At least `10s`. |
| `aggregation.flow_context_ttl` | `flush_interval` | How long an idle key is remembered after its last send. |
| `aggregation.port_rollup_threshold` | `10` | Ports per peer before a port is rolled up to `-1`. |
| `aggregation.port_rollup_disabled` | `false` | Turn port rollup off. |
| `aggregation.rollup_tracker_refresh_interval` | `5m` | Ports not seen for one to two of these intervals are forgotten by the rollup. |
| `aggregation.max_flows_per_flush_interval` | `0` (all) | Top-N by bytes per flush interval. |

### When records are sent

- The receiver checks every 10 s for keys that are due.
- A new key is first sent at a random time within the next flush interval, then every flush interval after that.
- The random start spreads the records evenly instead of sending them all at once every 5 minutes.
- On shutdown, every flow still held is sent, so a restart loses no traffic.

This is the Datadog agent's schedule (`aggregator_flush_interval: 300`, 10 s ticker, jittered first flush).

## Output

One log record per merged flow:
- `EventName` is `network.flow`.
- The timestamp is the flush time.
- There is no body.

| Attribute | Type | Description |
| --- | --- | --- |
| `source.address`, `destination.address` | string | IP addresses |
| `source.port`, `destination.port` | int | `-1` when rolled up |
| `network.transport` | string | `tcp`, `udp`, `icmp`, ... |
| `network.type` | string | `ipv4`, `ipv6` |
| `flow.io.bytes`, `flow.io.packets` | int | **Sampled** counts, summed over the window. Not multiplied by the sampling rate. |
| `flow.sampling_rate` | int | Sampling rate announced by the exporter (NetFlow v5 header, v9 / IPFIX option records, sFlow). `0` when none was announced. The backend multiplies: `bytes × max(sampling_rate, 1)`. |
| `flow.type` | string | `netflow_v5`, `netflow_v9`, `ipfix`, `sflow_5` |
| `flow.start`, `flow.end` | int | Unix ns: earliest start and latest end of the merged records |
| `flow.exporter.address` | string | Exporter (router) IP |
| `flow.namespace` | string | Namespace |
| `flow.device.id` | string | `<namespace>:<exporter ip>`, the `mwsnmp` device ID |
| `flow.in_if`, `flow.out_if` | int | Interface indexes (SNMP ifIndex) |
| `flow.ip_protocol` | int | IP protocol number |
| `flow.tcp_flags` | int | OR of the merged records' TCP flags |
| `flow.ip_tos` | int | IP ToS |
| `flow.src_mask`, `flow.dst_mask` | int | Prefix lengths |
| `flow.next_hop` | string | Next hop, when set |
| `flow.sequence_num` | int | Highest exporter sequence number seen |

A flow key is the namespace, exporter, source and destination address and port, IP protocol, ToS and input interface. This is the Datadog agent's key.

Device and interface names, geo-IP and ASN are not added here. The backend adds them when the record arrives, looked up by `flow.device.id` and `flow.in_if` / `flow.out_if`, as Datadog's backend does.

## Telemetry

| Metric | Description |
| --- | --- |
| `otelcol_receiver_mwnetflow_flows_received` | Raw flow records decoded |
| `otelcol_receiver_mwnetflow_flows_flushed` | Merged records sent. `received / flushed` is the merge ratio. |
| `otelcol_receiver_mwnetflow_flows_dropped` | Records dropped by top-N |
| `otelcol_receiver_mwnetflow_packets_dropped` | Packets dropped because a listener queue was full |
| `otelcol_receiver_mwnetflow_decode_errors` | Undecodable packets, by `kind` (`template_not_found` is expected until a v9 / IPFIX exporter sends its template) |
| `otelcol_receiver_mwnetflow_flow_contexts` | Flow keys held |

## Trying it without a collector

```sh
go run ./cmd/netflowprobe -listen 0.0.0.0:2055 -flush 1m -records
```

It prints one line per flush: records, bytes, sampling-adjusted bytes, rolled-up records and raw flows received. With `-records` it also prints each merged flow as JSON.

## Not done yet

- Flow direction (IPFIX field 61) is not decoded; goflow2 v2 does not map it by default.
- Bidirectional IPFIX records (RFC 5103) are not split into two flows, unlike the Datadog agent.
- No reverse DNS of private IPs. The Datadog agent does it here, because only the local network can resolve them.
- Exporter inventory (Datadog's `netflow_exporters` metadata) is not sent. The backend can derive it from `flow.exporter.address`.
