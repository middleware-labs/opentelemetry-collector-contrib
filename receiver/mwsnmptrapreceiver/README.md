# SNMP trap receiver (`mwsnmptrap`)

| Status    |           |
| --------- | --------- |
| Stability | [alpha]: logs |

Receives SNMP traps and informs (v1, v2c, v3) and emits each as a **log
record**: trap and variable names resolved from a traps database, the sending
device identified the same way as the [`mwsnmp`](../mwsnmpreceiver) receiver's
metrics and inventory. It follows the Datadog agent's
`network_devices.snmp_traps` (listener, config, traps database and payload),
so it works with the traps database Datadog ships and with files customers
generate for their own MIBs.

Traps are **pushed by devices**, so this is a separate receiver from the
polling `mwsnmp` receiver (as in the Datadog agent): one UDP listener that every
device is configured to send to, often on a different host, in its own logs
pipeline. Both share the device identity: use the same `namespace`.

## Configuration

```yaml
receivers:
  mwsnmptrap:
    listen_address: 0.0.0.0:9162      # default; port 162 needs CAP_NET_BIND_SERVICE
    namespace: default                # same as mwsnmp: device_id = <namespace>:<sender IP>
    community_strings: [public]       # accepted v1/v2c communities
    users:                            # accepted SNMPv3 users
      - user: otel
        auth_protocol: sha256         # md5, sha, sha224, sha256, sha384, sha512
        auth_key: ${env:TRAP_AUTH_KEY}
        priv_protocol: aes            # des, aes, aes192, aes256, aes192c, aes256c
        priv_key: ${env:TRAP_PRIV_KEY}
    tags: ["geolocation:mumbai-dc1"]  # key:value, added to every trap
    traps_db:
      dirs: [/etc/mw/traps_db]        # your own MIBs, in the traps database format
      disable_builtin: false
    queue_size: 1000
    stop_timeout: 5s

service:
  pipelines:
    logs/traps:
      receivers: [mwsnmptrap]
      processors: [batch]
      exporters: [otlp]
```

| Field | Default | Description |
| --- | --- | --- |
| `listen_address` | `0.0.0.0:9162` | Local UDP `host:port`. The Datadog agent's default port. |
| `namespace` | `default` | Part of `device_id`. Use the `mwsnmp` receiver's namespace so traps join the polled device. |
| `community_strings` | none | Accepted v1/v2c communities (constant-time compare). A trap with another community is dropped. |
| `users` | none | Accepted SNMPv3 USM users. At least one of `community_strings` and `users` is required. |
| `tags` | none | `key:value` tags put on every trap's resource. |
| `traps_db.dirs` | none | Directories of database files (`*.json`, `*.yaml`, `*.yml`, optionally `.gz`). Loaded after the built-in database; a trap defined in both takes the user file's definition. Files whose name starts with `dd_traps_db` load first, as in the Datadog agent. |
| `traps_db.disable_builtin` | `false` | Skip the embedded database. |
| `queue_size` | `1000` | Traps waiting for the pipeline. When full, new traps are dropped (`reason=queue_full`). |
| `stop_timeout` | `5s` | Wait for the listener to bind on start and to close on shutdown. |

With SNMPv3 users configured, the listener runs in v3 mode with a USM table,
which also accepts v1 and v2c traps (as in the Datadog agent). v2c informs are
acknowledged. The v3 engine ID is derived from the host name.

## Traps database

The built-in database is the one the Datadog agent ships
(`conf.d/snmp.d/traps_db/dd_traps_db.json.gz`): about 3,650 MIBs, 67,000 traps
and 40,000 variables, compiled ahead of time, so no MIB is parsed at run time.

For your own MIBs, generate a file in the same format and put it in a
`traps_db.dirs` directory, e.g. with Datadog's tool:

```sh
ddev meta snmp generate-traps-db -o ./traps_db/ ./mibs/MY-VENDOR-MIB.mib
```

The format, as JSON or YAML:

```yaml
traps:
  1.3.6.1.4.1.99999.0.1: {name: labPortFlap, mib: LAB-MIB}
vars:
  1.3.6.1.4.1.99999.1.2:
    name: labPortState
    enum: {1: stable, 2: flapping}
  1.3.6.1.4.1.99999.1.3:
    name: labAlarms
    bits: {0: power, 1: fan, 7: temperature}
```

A variable sent as a table instance (`ifOperStatus.12`) resolves to its column
by climbing the OID tree, stopping at nodes that are parents of other variables.

## Log record

One resource per trap (the sending device), one log record:

| Where | Field | Example |
| --- | --- | --- |
| Resource | `device_id` | `default:172.30.0.21` |
| Resource | `device_ip`, `snmp_device` | `172.30.0.21` (the UDP sender) |
| Resource | `device_namespace` | `default` |
| Resource | `service.name` | `snmp-traps` (Datadog's `ddsource`), so trap logs group as one service |
| Resource | configured `tags` | `geolocation: delhi-br2` |
| Attribute | `source` | `snmp-traps` (Datadog's `ddsource`) |
| Attribute | `snmp_version` | `1`, `2` or `3` |
| Attribute | `snmp_trap_oid`, `snmp_trap_name`, `snmp_trap_mib` | `1.3.6.1.6.3.1.1.5.3`, `linkDown`, `IF-MIB` |
| Attribute | `snmp_trap_not_enriched` | `true` when the trap OID is in no database |
| Attribute | `network.peer.address`, `network.peer.port` | sender |
| Timestamp | receipt time | |
| Severity | `error` for linkDown, `ok` (INFO) for linkUp, else `info` | as Datadog's backend sets the trap log status |

The body is Datadog's trap payload:

```json
{
  "snmpTrapOID": "1.3.6.1.6.3.1.1.5.3",
  "snmpTrapName": "linkDown",
  "snmpTrapMIB": "IF-MIB",
  "uptime": 123456,
  "ifIndex": 3,
  "ifAdminStatus": "up",
  "ifOperStatus": "down",
  "variables": [
    {"oid": "1.3.6.1.2.1.2.2.1.1.3", "type": "integer", "value": 3},
    {"oid": "1.3.6.1.2.1.2.2.1.7.3", "type": "integer", "value": 1},
    {"oid": "1.3.6.1.2.1.2.2.1.8.3", "type": "integer", "value": 2}
  ]
}
```

v1 traps also carry `enterpriseOID`, `genericTrap` and `specificTrap`; their
OID is built as in RFC 3584 (generic traps map to `1.3.6.1.6.3.1.1.5.<n+1>`,
enterprise-specific ones to `<enterprise>.0.<specific>`). Each resolved
variable also appears under its name: enums as text, BITS as the list of set
bits. Two differences from the Datadog agent: an octet string that is not
valid UTF-8 (a MAC address, binary data) is sent as `0x…` hex, since OTLP
strings must be UTF-8; and a `Counter64` above the int64 range is sent as a
decimal string.

## Telemetry

| Metric | Description |
| --- | --- |
| `otelcol_receiver_mwsnmptrap_received` | Notifications received, by `snmp_version` |
| `otelcol_receiver_mwsnmptrap_emitted` | Sent down the pipeline |
| `otelcol_receiver_mwsnmptrap_dropped` | Dropped, by `reason`: `unknown_community_string`, `queue_full`, `malformed`, `pipeline_error` |
| `otelcol_receiver_mwsnmptrap_traps_not_enriched` | Trap OID in no database |
| `otelcol_receiver_mwsnmptrap_vars_not_enriched` | Variable OIDs in no database |

[alpha]: https://github.com/open-telemetry/opentelemetry-collector/blob/main/docs/component-stability.md#alpha
