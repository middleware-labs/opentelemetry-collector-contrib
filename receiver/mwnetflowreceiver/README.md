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
      - scheme: ipfix     # same decoder, default port 4739

      - scheme: sflow
        port: 6343
    aggregation:
      flush_interval: 5m
```

| Field | Default | Description |
| --- | --- | --- |
| `namespace` | `default` | Part of each exporter's device ID, `<namespace>:<exporter ip>`. This is the same `host.id` the `mwsnmp` receiver gives the device, so flows can be joined to its name and interfaces. Use the same namespace in both receivers. |
| `listeners[].scheme` | — | `netflow` (v5, v9, IPFIX), `ipfix` (the same decoder; only the default port differs) or `sflow`. The Datadog agent's `flow_type` names `netflow5`, `netflow9` and `sflow5` are accepted too. |
| `listeners[].hostname` | all addresses | Address to bind. |
| `listeners[].port` | `2055` netflow, `4739` ipfix, `6343` sflow | UDP port. These are the Datadog agent's defaults. |
| `listeners[].sockets` / `workers` / `queue_size` | `1` / `1` / `1000` | goflow2 listener settings. `workers` defaults to 1, as in the Datadog agent. Raise `sockets` and `workers` for high rates. |
| `listeners[].namespace` | `namespace` | Per-listener override. |
| `listeners[].enable_biflow_parsing` | `false` | Split a bidirectional NetFlow v9 / IPFIX record into two flows. See [Bidirectional records](#bidirectional-records). |
| `listeners[].mapping` | none | Collect more NetFlow v9 / IPFIX fields. See [Extra fields](#extra-fields-mapping). |
| `aggregation.flush_interval` | `5m` | How often each flow key is sent. At least `10s`. |
| `aggregation.flow_context_ttl` | `flush_interval` | How long an idle key is remembered after its last send. |
| `aggregation.port_rollup_threshold` | `10` | Ports per peer before a port is rolled up to `-1`. |
| `aggregation.port_rollup_disabled` | `false` | Turn port rollup off. |
| `aggregation.rollup_tracker_refresh_interval` | `5m` | Ports not seen for one to two of these intervals are forgotten by the rollup. |
| `aggregation.max_flows_per_flush_interval` | `0` (all) | Top-N by bytes per flush interval. |
| `aggregation.buffer_size` | `10000` | Decoded flows queued between the listeners and the aggregator, as the Datadog agent's `aggregator_buffer_size`. When it is full, the listeners wait, and their `queue_size` queues fill and drop packets (`packets_dropped`). |
| `reverse_dns_enrichment_enabled` | `false` | Resolve private source and destination addresses to hostnames. See [Reverse DNS](#reverse-dns). |
| `stop_timeout` | `5s` | How long shutdown waits for the listeners to stop, as the Datadog agent's `stop_timeout`. After it, shutdown continues: packets still being decoded are dropped, and the flows already held are sent. |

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
| `source.address`, `destination.address` | string | IP addresses. Left out when the record has none (never `""`). |
| `source.port`, `destination.port` | string | Port number, `*` when rolled up (Datadog's format) |
| `network.transport` | string | `tcp`, `udp`, `icmp`, ... |
| `network.type` | string | `ipv4`, `ipv6` |
| `flow.io.bytes`, `flow.io.packets` | int | **Sampled** counts, summed over the window. Not multiplied by the sampling rate. |
| `flow.sampling_rate` | int | Sampling rate announced by the exporter (NetFlow v5 header, v9 / IPFIX option records, sFlow). `0` when none was announced. The backend multiplies: `bytes × max(sampling_rate, 1)`. |
| `flow.type` | string | `netflow5`, `netflow9`, `ipfix`, `sflow5` (Datadog's values) |
| `flow.direction` | string | `ingress` or `egress`, from NetFlow v9 / IPFIX field 61 (flowDirection). Records without it (NetFlow v5, sFlow) are `ingress`, as in the Datadog agent. |
| `source.reverse_dns_hostname`, `destination.reverse_dns_hostname` | string | PTR name of a private address, with reverse DNS enrichment on and once the lookup has answered |
| `flow.start`, `flow.end` | int | Unix seconds: earliest start and latest end of the merged records |
| `flow.exporter.address` | string | Exporter (router) IP. Left out when unknown (never `""`). |
| `flow.namespace` | string | Namespace |
| `flow.device.id` | string | `<namespace>:<exporter ip>`, the `mwsnmp` device ID |
| `flow.in_if`, `flow.out_if` | int | Interface indexes (SNMP ifIndex) |
| `flow.ip_protocol` | int | IP protocol number |
| `flow.tcp_flags` | int | Flags seen in the merged records, OR-ed into one byte: `FIN`=1, `SYN`=2, `RST`=4, `PSH`=8, `ACK`=16, `URG`=32, `ECE`=64, `CWR`=128. `18` is SYN and ACK, `0` none. Bits above the first byte (IPFIX `NS`) are dropped. |
| `flow.ip_tos` | int | IP ToS |
| `flow.dscp` | int | DSCP: the top 6 bits of the ToS |
| `flow.dscp_name` | string | `CS0`, `AF41`, `EF`, ...; `DSCP-<n>` when the code point has no name |
| `flow.src_mask`, `flow.dst_mask` | int | Prefix length of the address's network, e.g. `20` for `133.153.208.0/20`. `0` when the exporter sent none. The backend builds the CIDR from the address and the mask. |
| `flow.next_hop` | string | Next hop, when set |
| `source.mac`, `destination.mac` | string | MAC as `aa:bb:cc:dd:ee:ff`, only when the record has one: NetFlow v9 / IPFIX fields 56, 57, 80, 81, or the sFlow Ethernet header (never NetFlow v5). A merged flow keeps the first record's MACs. |
| `flow.sequence_num` | int | Highest exporter sequence number seen |

A flow key is the namespace, exporter, source and destination address and port, IP protocol, ToS and input interface (the Datadog agent's key), plus the direction. With the direction in the key, the ingress and egress records of one 5-tuple stay two flows. Without it, the merged flow would take the first record's direction.

Device and interface names, geo-IP and ASN are not added here. The backend adds them when the record arrives, looked up by `flow.device.id` and `flow.in_if` / `flow.out_if`, as Datadog's backend does.

### Bidirectional records

Some exporters, for example Cisco ASA NSEL, send one record for both directions of a connection. The record carries the initiator's and the responder's counts:
- bytes: IPFIX fields 231 and 232;
- packets: fields 298 and 299.

With `enable_biflow_parsing`, the record becomes two flows, as with the Datadog agent's option of the same name:

```
10.0.0.5:51000 -> 1.1.1.1:443    2,000 bytes   (initiator; direction from the record)
1.1.1.1:443    -> 10.0.0.5:51000 90,000 bytes  (responder; egress, addresses, ports and interfaces swapped)
```

There is no reverse flow when the responder sent nothing.

### Extra fields (mapping)

By default only the standard fields are read: addresses, ports, bytes, interfaces and so on. A NetFlow v9 / IPFIX record can carry many more. `mapping` adds them, as the Datadog agent's option of the same name does:

```yaml
listeners:
  - scheme: netflow
    mapping:
      - field: 95                    # IANA element ID: applicationId
        destination: application_id  # attribute name
        type: integer
      - field: 82                    # interfaceName
        destination: interface_name
        type: string
```

Every flow from that listener then also has `application_id` and `interface_name`.

| Key | Default | Description |
| --- | --- | --- |
| `field` | — | Element ID. Enterprise (PEN) fields are not supported, as in the Datadog agent. |
| `destination` | — | Attribute name. It may not be one of the receiver's own attributes, except the Datadog default field names below. |
| `type` | `hex` | `integer`, `string` (trailing NUL bytes removed) or `hex` (raw bytes as a hex string). |
| `endianness` | `big` | For `integer`: `big` or `little`. |

**Overriding a built-in value.** A `destination` that is one of the Datadog default field names replaces that value instead of adding an attribute. The names are:
- `source.ip`, `source.port`, `source.mask`, `source.mac`
- `destination.ip`, `destination.port`, `destination.mask`, `destination.mac`
- `bytes`, `packets`, `start`, `end` (seconds), `direction`
- `ip_protocol`, `ether_type`, `tcp_flags`, `tos`
- `ingress.interface`, `egress.interface`
- `exporter.ip`, `next_hop.ip`

Example: an exporter that puts the real server port in field 228:

```yaml
      - field: 228
        destination: destination.port
```

These fields keep their own type (`integer`, or `hex` for addresses). A different `type` is replaced, with a warning. They are applied before merging, so they change the flow key.

Mapped fields are not part of the flow key: when records merge, the first value of each field is kept, as in the Datadog agent.

### Reverse DNS

With `reverse_dns_enrichment_enabled`, the receiver looks up the PTR name of each **private** source and destination address, through the host's resolver. This follows the Datadog agent's `rdnsquerier` and its defaults:

| Rule | Value |
| --- | --- |
| Addresses looked up | private only. Only the local network's DNS knows them; public names are left to the backend. |
| When | in the background, when a flow key is first seen, so the name is usually known by the key's first send |
| Cache | 24 h, at most 1,000,000 addresses. A "no PTR record" answer is cached too. A failed lookup is retried after 5 min and keeps the previous name. |
| Rate | at most 1,000 lookups per second; 10 workers; queue of 5,000 (lookups beyond it are dropped and retried later) |

A lookup never delays a flow: a name that is not known yet is simply absent from that record.

## Telemetry

| Metric | Description |
| --- | --- |
| `otelcol_receiver_mwnetflow_flows_received` | Raw flow records decoded |
| `otelcol_receiver_mwnetflow_flows_flushed` | Merged records sent. `received / flushed` is the merge ratio. |
| `otelcol_receiver_mwnetflow_flows_dropped` | Records dropped by top-N |
| `otelcol_receiver_mwnetflow_packets_dropped` | Packets dropped because a listener queue was full |
| `otelcol_receiver_mwnetflow_decode_errors` | Undecodable packets, by `kind` (`template_not_found` is expected until a v9 / IPFIX exporter sends its template) |
| `otelcol_receiver_mwnetflow_flow_contexts` | Flow keys held |
| `otelcol_receiver_mwnetflow_buffer_length` | Decoded flows waiting in the buffer. Close to `buffer_size` means the aggregator cannot keep up. |

## Trying it without a collector

```sh
go run ./cmd/netflowprobe -listen 0.0.0.0:2055 -flush 1m -records [-rdns] [-biflow]
```

It prints one line per flush: records, bytes, sampling-adjusted bytes, rolled-up records and raw flows received. With `-records` it also prints each merged flow as JSON.

## Future improvements

- **Exporter list.** The Datadog agent also sends, with each flush, the list of exporters (routers) it got flows from: ID `<namespace>:<ip>:<flow type>`, IP and flow type. They go to the device metadata intake, so its Devices page can show "this device sends NetFlow", even for a router SNMP does not poll. Example:

  ```json
  "netflow_exporters": [{"id": "default:172.30.0.2:netflow5", "ip_address": "172.30.0.2", "flow_type": "netflow5"}]
  ```

  This receiver does not send it. Every flow record already carries `flow.exporter.address`, `flow.type` and `flow.device.id`, so the backend can keep an exporters table from the flows, for example by upserting a row the first time it sees a `flow.device.id` and refreshing a "last seen" time. If the backend needs it from the agent instead, the receiver could send one entity event per exporter per flush, like the `mwsnmp` receiver's inventory records.
- **RFC 5103 biflows.** These use reverse elements under PEN 29305 and are not split. Like the Datadog agent, only the initiator / responder fields (231/232/298/299) are used.
- **Enterprise (PEN) fields in `mapping`.** Not supported, as in the Datadog agent.
