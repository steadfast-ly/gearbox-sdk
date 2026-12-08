from __future__ import annotations

import io
import json
import logging

import pytest

from gearbox import (
    Credential,
    Credentials,
    api_key,
    bedrock_short_term_key,
    federated_token,
    new_credential,
)

from .conftest import TESTDATA


def load_vectors() -> list[dict[str, object]]:
    return json.loads((TESTDATA / "credentials.json").read_text(encoding="utf-8"))


def build(entries: list[dict[str, str]]) -> Credentials:
    credentials = Credentials()
    for entry in entries:
        credentials[entry["provider"]] = Credential(entry["type"], entry["value"])
    return credentials


@pytest.mark.parametrize("vector", load_vectors(), ids=lambda vector: str(vector["name"]))
def test_shared_credential_vectors(vector: dict[str, object]) -> None:
    entries = vector["credentials"]
    assert isinstance(entries, list)
    if vector["error"]:
        with pytest.raises(ValueError):
            build(entries).header()
        return
    assert build(entries).header() == vector["header"]


def test_credential_constructors_set_the_type() -> None:
    assert api_key("v").type == "api-key"
    assert bedrock_short_term_key("v").type == "bedrock-short-term"
    assert federated_token("v").type == "federated"
    assert new_credential("future-type", "v").type == "future-type"


def test_credential_rejects_an_empty_type_or_value() -> None:
    with pytest.raises(ValueError):
        new_credential("", "v")
    with pytest.raises(ValueError):
        api_key("")


def test_empty_set_has_no_header() -> None:
    assert Credentials().header() == ""
    assert str(Credentials()) == "Gearbox-Credentials{}"


def test_credentials_redact_every_formatting_path(caplog: pytest.LogCaptureFixture) -> None:
    secret = "super-secret-value"
    credential = api_key(secret)
    credentials = Credentials({"anthropic": credential})

    stream = io.StringIO()
    handler = logging.StreamHandler(stream)
    logger = logging.getLogger("gearbox.test.redaction")
    logger.addHandler(handler)
    logger.setLevel(logging.INFO)
    try:
        logger.info("credentials=%s", credentials)
        logger.info("credential=%r", credential)
    finally:
        logger.removeHandler(handler)

    with pytest.raises(ValueError) as raised:
        Credentials({"Anthropic": api_key(secret)}).header()

    renderings = [
        str(credential),
        repr(credential),
        f"{credential}",
        str(credentials),
        repr(credentials),
        f"{credentials}",
        stream.getvalue(),
        str(raised.value),
        repr(raised.value),
    ]
    for rendered in renderings:
        assert secret not in rendered


def test_credentials_never_serialise_the_value() -> None:
    secret = "super-secret-value"
    credential = api_key(secret)
    with pytest.raises(TypeError):
        json.dumps(credential)
    with pytest.raises(TypeError):
        json.dumps(Credentials({"anthropic": credential}))


def test_credentials_refuse_pickle_and_copy() -> None:
    import copy
    import pickle

    credential = api_key("super-secret-value")
    credentials = Credentials({"anthropic": credential})
    for value in (credential, credentials):
        with pytest.raises(TypeError, match="header-only"):
            pickle.dumps(value)
        with pytest.raises(TypeError, match="header-only"):
            copy.copy(value)
        with pytest.raises(TypeError, match="header-only"):
            copy.deepcopy(value)
