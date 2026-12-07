"""Supplied provider credentials and their RFC 9651 header.

The credential value is private and every rendering path is redacted: ``repr``,
``str``, logging and an exception message never carry it. The only place it is
written is :meth:`Credentials.header`, which the client puts on the wire.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import NoReturn, SupportsIndex

API_KEY = "api-key"
BEDROCK_SHORT_TERM = "bedrock-short-term"
FEDERATED = "federated"


class Credential:
    """One provider credential: a value and its required ``type`` parameter."""

    __slots__ = ("_type", "_value")

    def __init__(self, credential_type: str, value: str) -> None:
        if not credential_type:
            raise ValueError("gearbox: credential type is empty")
        if not value:
            raise ValueError("gearbox: credential value is empty")
        self._type = credential_type
        self._value = value

    @property
    def type(self) -> str:
        """The credential's ``type`` parameter."""
        return self._type

    def __str__(self) -> str:
        return f"{self._type}:[REDACTED]"

    def __repr__(self) -> str:
        return self.__str__()

    def __eq__(self, other: object) -> bool:
        if not isinstance(other, Credential):
            return NotImplemented
        return self._type == other._type and self._value == other._value

    def __hash__(self) -> int:
        return hash((self._type, self._value))

    def __reduce_ex__(self, protocol: SupportsIndex) -> NoReturn:
        raise TypeError("gearbox: credentials are header-only and cannot be pickled")


def api_key(value: str) -> Credential:
    """An API-key credential."""
    return Credential(API_KEY, value)


def bedrock_short_term_key(value: str) -> Credential:
    """A Bedrock short-term API-key credential."""
    return Credential(BEDROCK_SHORT_TERM, value)


def federated_token(value: str) -> Credential:
    """A token the application minted from its own identity."""
    return Credential(FEDERATED, value)


def new_credential(credential_type: str, value: str) -> Credential:
    """Build a credential of a type this client does not know yet."""
    return Credential(credential_type, value)


class Credentials(dict[str, Credential]):
    """The set sent in the ``Gearbox-Credentials`` header, keyed by provider."""

    def __init__(self, values: Mapping[str, Credential] | None = None) -> None:
        super().__init__(values or {})

    def __str__(self) -> str:
        if not self:
            return "Gearbox-Credentials{}"
        providers = sorted(self)
        rendered = ", ".join(f"{provider}:{self[provider]}" for provider in providers)
        return f"Gearbox-Credentials{{{rendered}}}"

    def __repr__(self) -> str:
        return self.__str__()

    def __reduce_ex__(self, protocol: SupportsIndex) -> NoReturn:
        raise TypeError("gearbox: credentials are header-only and cannot be pickled")

    def header(self) -> str:
        """Serialise the set as the contract's RFC 9651 dictionary.

        Providers are sorted, each value is a quoted sf-string, and every
        member carries its required ``type`` parameter. A value the grammar
        cannot carry is an error, never a mangled header.
        """
        if not self:
            return ""
        parts: list[str] = []
        for provider in sorted(self):
            validate_key(provider)
            credential = self[provider]
            if not isinstance(credential, Credential):
                raise ValueError(f"gearbox: provider {provider!r} is not a Credential")
            validate_sf_string(credential._value)
            validate_sf_string(credential.type)
            parts.append(
                f"{provider}={write_sf_string(credential._value)};"
                f"type={write_sf_string(credential.type)}"
            )
        return ", ".join(parts)


def validate_key(key: str) -> None:
    """Enforce RFC 9651's dictionary key grammar."""
    if not key:
        raise ValueError("gearbox: provider key is empty")
    first = key[0]
    if not ("a" <= first <= "z" or first == "*"):
        raise ValueError(f"gearbox: provider key {key!r} must start with a lowercase letter or '*'")
    for char in key[1:]:
        if not ("a" <= char <= "z" or "0" <= char <= "9" or char in "_-.*"):
            raise ValueError(
                f"gearbox: provider key {key!r} contains an invalid character {char!r}"
            )


def validate_sf_string(value: str) -> None:
    """Reject a character the sf-string grammar cannot carry."""
    for char in value:
        if ord(char) < 0x20 or ord(char) > 0x7E:
            raise ValueError(
                f"gearbox: character {char!r} is not allowed in a structured-field string"
            )


def write_sf_string(value: str) -> str:
    """Write a quoted sf-string, escaping the two characters the grammar requires."""
    escaped = value.replace("\\", "\\\\").replace('"', '\\"')
    return f'"{escaped}"'
