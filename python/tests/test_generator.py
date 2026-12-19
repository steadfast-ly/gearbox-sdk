from __future__ import annotations

import importlib.util
import sys

import pytest
import yaml

from .conftest import ROOT


def load_generator():
    path = ROOT / "tools" / "pygen" / "generate.py"
    spec = importlib.util.spec_from_file_location("pygen_generate", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


generate = load_generator()


def test_naming_helpers() -> None:
    assert generate.pascal("schemaVersion") == "SchemaVersion"
    assert generate.pascal("call.succeeded") == "CallSucceeded"
    assert generate.snake("schemaVersion") == "schema_version"
    assert generate.snake("from") == "from_"
    assert generate.snake("class") == "class_"
    assert generate.constant_name("call.succeeded") == "CALL_SUCCEEDED"
    assert generate.constant_name("") == "EMPTY"
    assert generate.singular("flags") == "flag"
    assert generate.singular("status") == "status"


def test_request_models_forbid_and_response_models_allow_unknowns() -> None:
    document = {
        "components": {
            "schemas": {
                "Request": {
                    "type": "object",
                    "additionalProperties": False,
                    "required": ["kind"],
                    "properties": {"kind": {"type": "string", "enum": ["a", "b"]}},
                },
                "Response": {
                    "type": "object",
                    "required": ["state"],
                    "properties": {
                        "state": {"type": "string", "x-open-enum": ["one", "two"]},
                        "free": {"additionalProperties": True},
                    },
                },
            }
        },
        "paths": {
            "/v1/things": {
                "post": {
                    "requestBody": {
                        "content": {
                            "application/json": {"schema": {"$ref": "#/components/schemas/Request"}}
                        }
                    },
                    "responses": {
                        "200": {
                            "content": {
                                "application/json": {
                                    "schema": {"$ref": "#/components/schemas/Response"}
                                }
                            },
                            "x-problem-types": ["thing_missing"],
                        }
                    },
                }
            }
        },
    }
    rendered = generate.Builder(document).build()
    assert "class Request(BaseModel):" in rendered
    assert 'extra="forbid"' in rendered
    assert "class Response(BaseModel):" in rendered
    assert 'extra="allow"' in rendered
    assert "class ResponseState(OpenEnum):" in rendered
    assert "_KNOWN_VALUES = frozenset({'one', 'two'})" in rendered
    assert "free: Any | None" in rendered
    assert "class RequestKind(StrEnum):" in rendered
    problems = generate.render_problems(generate.Builder(document).problem_types())
    assert '"thing_missing"' in problems


def test_an_unnamed_inline_object_is_refused() -> None:
    document = {
        "components": {
            "schemas": {
                "Response": {
                    "type": "object",
                    "properties": {
                        "nested": {
                            "type": "object",
                            "properties": {"value": {"type": "string"}},
                        }
                    },
                }
            }
        },
        "paths": {},
    }
    with pytest.raises(generate.GenerationError, match="INLINE_NAMES"):
        generate.Builder(document).build()


def test_a_request_enum_marked_open_is_open() -> None:
    document = {
        "components": {
            "schemas": {
                "Request": {
                    "type": "object",
                    "properties": {"kind": {"type": "string", "x-open-enum": ["a", "b"]}},
                }
            }
        },
        "paths": {
            "/v1/things": {
                "post": {
                    "requestBody": {
                        "content": {
                            "application/json": {"schema": {"$ref": "#/components/schemas/Request"}}
                        }
                    }
                }
            }
        },
    }
    rendered = generate.Builder(document).build()
    assert "class RequestKind(OpenEnum):" in rendered
    assert "_KNOWN_VALUES = frozenset({'a', 'b'})" in rendered


def test_a_plain_request_enum_stays_closed() -> None:
    document = {
        "components": {
            "schemas": {
                "Request": {
                    "type": "object",
                    "properties": {"kind": {"type": "string", "enum": ["a", "b"]}},
                }
            }
        },
        "paths": {
            "/v1/things": {
                "post": {
                    "requestBody": {
                        "content": {
                            "application/json": {"schema": {"$ref": "#/components/schemas/Request"}}
                        }
                    }
                }
            }
        },
    }
    rendered = generate.Builder(document).build()
    assert "class RequestKind(StrEnum):" in rendered
    assert "RequestKind(OpenEnum)" not in rendered


def test_wave2_stream_schemas_are_generated() -> None:
    document = yaml.safe_load(
        (ROOT / "tools" / "specprep" / "testdata" / "wave2-stream.yaml").read_text(encoding="utf-8")
    )
    rendered = generate.Builder(document).build()
    for want in [
        "class StreamEventUnknown(BaseModel):",
        "class StreamBlock(BaseModel):",
        "class StreamDelta(BaseModel):",
        "class StreamCallEndEvent(Call):",
        "class StreamCallDetachedEvent(Call):",
        "class StreamBlockStartEventBlockType(OpenEnum):",
        "class StreamBlockDeltaEventDeltaType(OpenEnum):",
        "class StreamGapEventReason(OpenEnum):",
        "class CallDelivery(OpenEnum):",
        "def terminal(self) -> bool:",
        "from typing import Annotated, Any, ClassVar, Literal",
        "StreamEvent = StreamCallStartEvent | StreamCallStateEvent | "
        "StreamAttemptStartEvent | StreamResetEvent | StreamGapEvent | "
        "StreamBlockStartEvent | StreamBlockDeltaEvent | StreamBlockStopEvent | "
        "StreamCallEndEvent | StreamCallDetachedEvent | StreamEventUnknown",
        "type: Literal['call.start']",
        "type: Literal['call.end']",
        "type: Literal['call.detached']",
        "state: CallState",
        "flags: list[CallFlag]",
        "purpose: AttemptPurpose",
    ]:
        assert want in rendered, want
    for duplicate in [
        "StreamCallStartEventState",
        "StreamCallStartEventFlag",
        "StreamCallStateEventState",
        "StreamAttemptStartEventPurpose",
        "StreamResetEventPurpose",
    ]:
        assert duplicate not in rendered, duplicate
    assert "class Call(BaseModel):" in rendered
    assert "Annotated[GearboxError | None, BeforeValidator(_coerce_problem)]" in rendered

    end = rendered.split("class StreamCallEndEvent(Call):", 1)[1].split("\nclass ", 1)[0]
    assert "error:" not in end
    assert "type: Literal['call.end']" in end


def test_a_response_enum_without_x_open_enum_is_refused() -> None:
    document = {
        "components": {
            "schemas": {
                "Response": {
                    "type": "object",
                    "properties": {"kind": {"type": "string", "enum": ["a", "b"]}},
                }
            }
        },
        "paths": {},
    }
    with pytest.raises(generate.GenerationError, match="response enum"):
        generate.Builder(document).build()


def test_literal_is_only_for_response_oneof_branch_properties() -> None:
    request_doc = {
        "components": {
            "schemas": {
                "Request": {
                    "type": "object",
                    "properties": {"kind": {"type": "string", "enum": ["only"]}},
                }
            }
        },
        "paths": {
            "/v1/things": {
                "post": {
                    "requestBody": {
                        "content": {
                            "application/json": {"schema": {"$ref": "#/components/schemas/Request"}}
                        }
                    }
                }
            }
        },
    }
    rendered = generate.Builder(request_doc).build()
    assert "class RequestKind(StrEnum):" in rendered
    assert "Literal['only']" not in rendered

    outside_doc = {
        "components": {
            "schemas": {
                "Response": {
                    "type": "object",
                    "properties": {"kind": {"type": "string", "enum": ["only"]}},
                }
            }
        },
        "paths": {},
    }
    with pytest.raises(generate.GenerationError, match="response enum"):
        generate.Builder(outside_doc).build()

    branch_doc = {
        "components": {
            "schemas": {
                "Response": {"oneOf": [{"$ref": "#/components/schemas/ResponseBranch"}]},
                "ResponseBranch": {
                    "type": "object",
                    "required": ["type"],
                    "properties": {"type": {"type": "string", "enum": ["only"]}},
                },
            }
        },
        "paths": {},
    }
    rendered = generate.Builder(branch_doc).build()
    assert "type: Literal['only']" in rendered
    assert "ResponseBranchType" not in rendered


def test_enum_aliases_resolve_regardless_of_schema_order() -> None:
    document = {
        "components": {
            "schemas": {
                "StreamCallStartEvent": {
                    "type": "object",
                    "required": ["state"],
                    "properties": {
                        "state": {
                            "type": "string",
                            "x-open-enum": ["accepted", "running"],
                        }
                    },
                },
                "Call": {
                    "type": "object",
                    "required": ["state"],
                    "properties": {
                        "state": {
                            "type": "string",
                            "x-open-enum": ["accepted", "running"],
                        }
                    },
                },
            }
        },
        "paths": {},
    }
    rendered = generate.Builder(document).build()
    assert "class CallState(OpenEnum):" in rendered
    assert "state: CallState" in rendered
    assert "StreamCallStartEventState" not in rendered
