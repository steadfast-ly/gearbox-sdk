# steadfast-gearbox

Python client and pydantic-ai model adapter for
[Gearbox](https://steadfast-ly.github.io/gearbox-sdk/), the LLM gateway that
runs each Call -- one model request -- as a durable job.

```sh
pip install steadfast-gearbox
```

```python
import gearbox
```

Requires Python 3.11 or newer. The package is released from the same repository
as the Go client and versioned together with it; see the
[documentation](https://steadfast-ly.github.io/gearbox-sdk/) and
[versioning](https://steadfast-ly.github.io/gearbox-sdk/concepts/versioning/).

Licensed under Apache-2.0.
