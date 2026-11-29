---
type: "API Reference"
title: "scriptling.csv"
description: "CSV parsing and formatting (string-based, no filesystem access)."
resource: "https://scriptling.dev/reference/libraries/utilities/csv/"
tags:
  - "libraries"
  - "utilities"
  - "data-formats"
status: stable
generated:
  by: knot/scripts/generate-scripting-docs.mjs
sources:
  - resource: "https://scriptling.dev/reference/libraries/utilities/csv/"
---
# scriptling.csv

A script can import it as `csv` too: `import csv` gets this library, not Python's.

The `scriptling.csv` library provides CSV parsing and formatting using Go's `encoding/csv` (RFC 4180 compliant). Unlike Python's `csv` module (which works with file objects), this library operates on strings: `loads()` a CSV string into rows, or `dumps()` rows into a CSV string.

Available in all environments (including MCP — no filesystem access required).

## Available Functions

| Function | Description |
|----------|-------------|
| `loads(content, delimiter=",")` | Parse CSV text into a list of rows (lists). |
| `loads_dict(content, delimiter=",")` | Parse CSV text into a list of dicts (first row = headers). |
| `dumps(rows, delimiter=",")` | Format a list of lists into CSV text. |
| `dumps_dict(rows, delimiter=",", columns=None)` | Format a list of dicts into CSV text. |

## Functions

### `loads(content, delimiter=",")`

Parse a CSV string into a list of rows. Handles quoting, embedded commas, and embedded newlines per RFC 4180.

**Parameters:**
- `content` (`str`): CSV text to parse.
- `delimiter` (`str`, keyword-only): Field delimiter character. Default: `","`.

**Returns:** `list[list[str]]`: rows of string values.

```python
import scriptling.csv as csv

text = "name,age\nAlice,30\nBob,25\n"
rows = csv.loads(text)
# [['name', 'age'], ['Alice', '30'], ['Bob', '25']]

# Quoted fields with embedded commas
rows = csv.loads('a,b\n"hello, world",x\n')
# [['a', 'b'], ['hello, world', 'x']]
```

### `loads_dict(content, delimiter=",")`

Parse CSV text where the first row contains column headers. Each subsequent row becomes a dict mapping header names to cell values.

**Returns:** `list[dict]`: list of dicts keyed by header names.

```python
import scriptling.csv as csv

people = csv.loads_dict("name,age\nAlice,30\nBob,25\n")
# [{'name': 'Alice', 'age': '30'}, {'name': 'Bob', 'age': '25'}]
print(people[0]["name"])  # Alice
```

### `dumps(rows, delimiter=",")`

Format a list of lists into CSV text. Values containing commas, quotes, or newlines are automatically quoted.

**Parameters:**
- `rows` (`list[list[str]]`): Rows to format.
- `delimiter` (`str`, keyword-only): Field delimiter. Default: `","`.

**Returns:** `str`: CSV-formatted text.

```python
import scriptling.csv as csv

text = csv.dumps([["a", "b"], ["1,000", "2"]])
# 'a,b\n"1,000",2\n'
```

### `dumps_dict(rows, delimiter=",", columns=None)`

Format a list of dicts into CSV text with a header row. Column headers are taken from the `columns` kwarg if provided, otherwise from the sorted keys of the first dict.

**Parameters:**
- `rows` (`list[dict]`): Dicts to format.
- `delimiter` (`str`, keyword-only): Field delimiter. Default: `","`.
- `columns` (`list[str]`, keyword-only): Explicit column order. Default: sorted keys.

**Returns:** `str`: CSV-formatted text with header row.

```python
import scriptling.csv as csv

text = csv.dumps_dict([
    {"name": "Alice", "age": "30"},
    {"name": "Bob", "age": "25"},
], columns=["name", "age"])
# 'name,age\nAlice,30\nBob,25\n'
```
