---
type: "API Reference"
title: "msgpack"
description: "Parse and generate MessagePack binary data."
resource: "https://scriptling.dev/reference/libraries/data-formats/msgpack/"
tags:
  - "libraries"
  - "data-formats"
status: stable
generated:
  by: knot/scripts/generate-scripting-docs.mjs
sources:
  - resource: "https://scriptling.dev/reference/libraries/data-formats/msgpack/"
---
# msgpack

The `msgpack` library serialises Scriptling values to [MessagePack](https://msgpack.org/) binary form and parses MessagePack payloads back into Scriptling values. It is the binary counterpart to [`json`](https://scriptling.dev/reference/libraries/data-formats/json/) — more compact and faster, at the cost of human readability.

`packb` returns a [`bytes`](https://scriptling.dev/reference/libraries/data-formats/bytes/) value; `unpackb` takes one.

## Available Functions

| Function | Description |
|----------|-------------|
| `packb(obj)` | Serialise a Scriptling value to MessagePack `bytes`. |
| `unpackb(packed)` | Parse MessagePack `bytes` into a Scriptling value. |
| `pack(obj)` | Alias for `packb()`. |
| `unpack(packed)` | Alias for `unpackb()`. |

## Functions

### `packb(obj)`

Converts a Scriptling value (`dict`, `list`, `tuple`, `str`, `int`, `float`, `bool`, `None`, or `bytes`) to its MessagePack binary representation.

**Parameters:**
- `obj`: Value to serialise. `bytes` round-trips as msgpack `bin`; `str` as msgpack `str`; tuples and lists both encode as msgpack arrays.

**Returns:** [`bytes`](https://scriptling.dev/reference/libraries/data-formats/bytes/): the MessagePack-encoded payload.

**Raises:** `RecursionError`: if `obj` nests more than 10,000 levels deep. The value would otherwise be cut short and the output silently corrupt.

```python
import msgpack

payload = msgpack.packb({"user": "alice", "id": 42})
# payload is a bytes value
```

### `unpackb(packed)`

Parses MessagePack bytes back into a Scriptling value. msgpack `bin` decodes to [`bytes`](https://scriptling.dev/reference/libraries/data-formats/bytes/); msgpack `str` decodes to `str`; integers are clamped to Scriptling's int64.

**Parameters:**
- `packed` (`bytes`): A `bytes` value containing a MessagePack payload.

**Returns:** `dict`, `list`, `str`, `int`, `float`, `bool`, `None`, or `bytes`: the decoded value.

**Raises:** `Error`: if `packed` is not a `bytes` value or the payload is malformed.

```python
import msgpack

payload = msgpack.packb({"name": "alice"})
data = msgpack.unpackb(payload)
print(data["name"])  # "alice"
```

## Round-tripping

Every supported value type round-trips losslessly:

```python
import msgpack

values = [
    None, True, False,
    0, -5, 12345,
    3.14,
    "hello",
    [1, 2, 3],
    {"a": 1, "b": [2, 3]},
]

for v in values:
    assert msgpack.unpackb(msgpack.packb(v)) == v
```

Binary data round-trips as `bytes`:

```python
import msgpack

binary = bytes([0, 128, 255, 1, 254])
assert msgpack.unpackb(msgpack.packb(binary)) == binary
```

## Limitations

- **`ext` types** (msgpack timestamp, application-defined extensions) are not supported.
- **Streaming `Packer` / `Unpacker` classes** are intentionally omitted — `packb` / `unpackb` cover the one-shot use case.
- **Large integers** clamp to Scriptling's int64 range, matching [`json`](https://scriptling.dev/reference/libraries/data-formats/json/)'s behaviour.
