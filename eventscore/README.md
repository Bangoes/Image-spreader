# eventscore

Follow any source of events, and give a score to what matters in them, with rules written as data. A Go module without any
dependency, used by image-spreader and by vigie.

```
listeners ──► gate ──► queue ──► engine (rules) ──► findings, each with a score
```

| Package | Content |
|---|---|
| [`event`](event/) | The common format: a [CloudEvent 1.0](https://cloudevents.io) whose data is a flat set of fields, such as `object.namespace` |
| [`listener`](listener/) | `Listener`, one per source; `Run` starts them and restarts each one that fails; `Gate` leaves out what no rule can match |
| [`object`](object/) | Turns the objects of any API into events, from a list of paths. Only a change of these fields gives an event |
| [`queue`](queue/) | The queue that every listener shares, bounded, in memory. The interface has two calls, so that a broker can replace it |
| [`rule`](rule/) | Rules, their conditions, the index, the engine, and `Overlay` to change defaults item by item |

## Rules

```json
{
  "scores": {"critical": 40},
  "lists": {"quiet": ["payments", "identity"]},
  "rules": [
    {
      "id": "shell",
      "events": ["audit.request"],
      "when": [{"field": "object.subresource", "is": "exec"}, {"field": "object.namespace", "is": "$quiet"}],
      "severity": "critical",
      "title": "Shell in {object.namespace}"
    }
  ]
}
```

All the tests of one condition look at the same value: on a list of ports, `{"field": "ports", "min": 30000, "max": 32767}` asks
for one port between the two.

A program that uses the module knows neither the rules nor their number. [`rule/config.go`](rule/config.go) describes every
key.

## Speed

`Compile` files each rule under its types of events and, when one of its conditions asks for exact values, under those values.
An event then only meets the rules filed under what it holds. The cheapest conditions of a rule are tested first, and texts are
only written for a finding.

`go test ./rule -bench .` compares this with a test of every rule, for an event that no rule matches. On a laptop:

| Rules | With the index | Every rule |
|---|---|---|
| 30 | 78 ns | 1.7 µs |
| 300 | 78 ns | 18 µs |
| 3000 | 78 ns | 344 µs |

A listener that runs far from the engine can hold the same rules in a `Sampler`: what no rule wants is never sent.
