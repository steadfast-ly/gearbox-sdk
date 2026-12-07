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

Requires Python 3.11 or newer. The package contains a synchronous `Client`, an
`AsyncClient` with the same surface, and a pydantic-ai `Model` adapter:

```sh
pip install 'steadfast-gearbox[pydantic-ai]'
```

```python
from pydantic_ai import Agent

from gearbox import Client
from gearbox.pydantic_ai import GearboxModel, make_agent

client = Client("https://gearbox.example.com", token="api-key")
agent = make_agent(GearboxModel(client, "claude"), output_type=str)
print(agent.run_sync("Hello.").output)
```

The package is released from the same repository as the Go client and versioned
together with it; see the [Python guide](https://steadfast-ly.github.io/gearbox-sdk/guides/python/),
the [documentation](https://steadfast-ly.github.io/gearbox-sdk/) and
[versioning](https://steadfast-ly.github.io/gearbox-sdk/concepts/versioning/).

Licensed under Apache-2.0.
