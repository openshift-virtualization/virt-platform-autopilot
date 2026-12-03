#!/usr/bin/env python3
"""
Validate .coderabbit.yaml.

A broken CodeRabbit configuration never fails loudly: an unknown key is
dropped, and `mode: apply` silently no-ops on a label that does not exist in
the repository. Both failure modes leave reviews quietly degraded, so they are
checked here instead.

Checks:
  1. Structure   - every label in a mutually exclusive group has instructions,
                   no duplicate label instructions.
  2. Schema      - the file validates against the reviewed, pinned CodeRabbit
                   schema for its declared `version`.
  3. Labels      - every label the config can apply, and every label it filters
                   on in auto_review.labels, exists in the repository.

Schema and label checks need network access. Label checks use a GitHub token
when available and retry anonymously if authentication fails. When a
prerequisite is missing the check is skipped with a warning; pass --strict
(used in CI) to turn a skipped dependency into a failure. Infrastructure
failures remain warnings because they are not defects in the configuration.

Exits 1 and emits GitHub Actions annotations on violations.
"""

import argparse
import hashlib
import http.client
import json
import os
import sys
import urllib.error
import urllib.request

import yaml
from yaml.constructor import ConstructorError
from yaml.resolver import BaseResolver

CONFIG = ".coderabbit.yaml"
SCHEMA_URL = "https://www.coderabbit.ai/integrations/schema.v{version}.json"
DEFAULT_REPO = "openshift-virtualization/virt-platform-autopilot"
TIMEOUT = 30
SUPPORTED_VERSION = 3
SCHEMA_SHA256 = "063fa5a9670f4b51a11be0c20da2c6d558d8a5f31f39dffdeb2d836c689a28bd"

errors = []
warnings = []


class UniqueKeyLoader(yaml.SafeLoader):
    """Safe YAML loader that rejects duplicate mapping keys."""


def construct_unique_mapping(loader, node, deep=False):
    """Construct a mapping while rejecting duplicate or unhashable keys."""
    loader.flatten_mapping(node)
    mapping = {}
    for key_node, value_node in node.value:
        key = loader.construct_object(key_node, deep=deep)
        try:
            if key in mapping:
                raise ConstructorError(
                    "while constructing a mapping",
                    node.start_mark,
                    f"found duplicate key ({key!r})",
                    key_node.start_mark,
                )
        except TypeError as exc:
            raise ConstructorError(
                "while constructing a mapping",
                node.start_mark,
                "found unhashable key",
                key_node.start_mark,
            ) from exc
        mapping[key] = loader.construct_object(value_node, deep=deep)
    return mapping


UniqueKeyLoader.add_constructor(
    BaseResolver.DEFAULT_MAPPING_TAG, construct_unique_mapping
)


def error(message):
    errors.append(message)
    print(f"::error file={CONFIG}::{message}", file=sys.stderr)


def warn(message):
    warnings.append(message)
    print(f"::warning file={CONFIG}::{message}", file=sys.stderr)


def infrastructure_failure(message):
    """Report infrastructure trouble without failing configuration validation."""
    warn(message)


def label_config(config):
    """Return the V3 output.metadata.labels block, or an empty dict."""
    return (
        config.get("reviews", {})
        .get("output", {})
        .get("metadata", {})
        .get("labels", {})
    )


def declared_labels(config):
    """Labels CodeRabbit may apply, in declaration order."""
    return [
        entry["label"]
        for entry in label_config(config).get("instructions", [])
        if isinstance(entry, dict) and "label" in entry
    ]


def filter_labels(config):
    """Repository labels auto_review.labels matches on, without the '!' prefix."""
    raw = config.get("reviews", {}).get("auto_review", {}).get("labels", []) or []
    return [entry.lstrip("!") for entry in raw if entry.lstrip("!")]


def check_structure(config):
    """Labels are declared once, and groups only reference declared labels."""
    reviews = config.get("reviews", {})
    if not isinstance(reviews, dict):
        error("reviews must be a mapping")
        return False

    output = reviews.get("output", {})
    if not isinstance(output, dict):
        error("reviews.output must be a mapping")
        return False
    metadata = output.get("metadata", {})
    if not isinstance(metadata, dict):
        error("reviews.output.metadata must be a mapping")
        return False
    labels = metadata.get("labels", {})
    if not isinstance(labels, dict):
        error("reviews.output.metadata.labels must be a mapping")
        return False

    auto_review = reviews.get("auto_review", {})
    if not isinstance(auto_review, dict):
        error("reviews.auto_review must be a mapping")
        return False
    auto_review_labels = auto_review.get("labels", []) or []
    if not isinstance(auto_review_labels, list) or not all(
        isinstance(label, str) for label in auto_review_labels
    ):
        error("reviews.auto_review.labels must be a list of strings")
        return False

    instructions = labels.get("instructions", []) or []
    if not isinstance(instructions, list) or not all(
        isinstance(entry, dict)
        and isinstance(entry.get("label"), str)
        and isinstance(entry.get("instructions"), str)
        for entry in instructions
    ):
        error("reviews.output.metadata.labels.instructions must be a list of mappings")
        return False

    groups = labels.get("mutually_exclusive_groups", {}) or {}
    if not isinstance(groups, dict) or not all(
        isinstance(group, str)
        and isinstance(members, list)
        and all(isinstance(member, str) for member in members)
        for group, members in groups.items()
    ):
        error(
            "reviews.output.metadata.labels.mutually_exclusive_groups must be "
            "a mapping of string lists"
        )
        return False

    declared = declared_labels(config)

    seen = set()
    for name in declared:
        if name in seen:
            error(f"label {name!r} has more than one instructions entry")
        seen.add(name)

    for group, members in groups.items():
        for name in members:
            if name not in seen:
                error(
                    f"mutually exclusive group {group!r} references label "
                    f"{name!r}, which has no instructions entry"
                )

    return True

def check_schema(config, strict):
    """Validate the config against CodeRabbit's published schema."""
    try:
        import jsonschema
    except ImportError:
        message = "jsonschema is not installed, skipping schema validation"
        error(message) if strict else warn(message)
        return

    url = SCHEMA_URL.format(version=SUPPORTED_VERSION)
    try:
        with urllib.request.urlopen(url, timeout=TIMEOUT) as response:
            schema_bytes = response.read()
        schema = json.loads(schema_bytes)
    except (
        urllib.error.URLError,
        json.JSONDecodeError,
        TimeoutError,
        http.client.HTTPException,
        OSError,
    ) as exc:
        infrastructure_failure(f"could not fetch {url} ({exc}), skipping schema validation")
        return

    actual_hash = hashlib.sha256(schema_bytes).hexdigest()
    if actual_hash != SCHEMA_SHA256:
        error(
            "CodeRabbit schema content differs from the reviewed SHA-256; "
            "update SCHEMA_SHA256 only after reviewing the schema change"
        )
        return

    validator = jsonschema.Draft202012Validator(schema)
    violations = sorted(validator.iter_errors(config), key=lambda e: list(e.path))
    for violation in violations:
        path = ".".join(str(part) for part in violation.path) or "<root>"
        error(f"schema violation at {path}: {violation.message}")

    if not violations:
        print(f"Schema v{SUPPORTED_VERSION}: valid")


def repository_labels(repo, token, strict):
    """Return the set of label names in the repository, or None on failure."""
    names = set()
    page = 1
    while True:
        url = f"https://api.github.com/repos/{repo}/labels?per_page=100&page={page}"
        headers = {
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        }
        if token:
            headers["Authorization"] = f"Bearer {token}"
        request = urllib.request.Request(url, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=TIMEOUT) as response:
                batch = json.load(response)
        except (
            urllib.error.URLError,
            json.JSONDecodeError,
            TimeoutError,
            http.client.HTTPException,
            OSError,
        ) as exc:
            if token:
                warn(
                    f"authenticated label lookup for {repo} failed ({exc}), "
                    "retrying anonymously"
                )
                return repository_labels(repo, None, strict)
            infrastructure_failure(
                f"could not list labels for {repo} ({exc}), skipping label check"
            )
            return None

        if not batch:
            return names
        names.update(item["name"] for item in batch)
        page += 1


def check_labels(config, repo, strict):
    """Every label the config names must exist in the repository."""
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    existing = repository_labels(repo, token, strict)
    if existing is None:
        return

    for name in dict.fromkeys(declared_labels(config)):
        if name not in existing:
            error(
                f"label {name!r} has instructions but does not exist in {repo}; "
                f"CodeRabbit cannot apply it"
            )

    for name in filter_labels(config):
        if name not in existing:
            error(
                f"auto_review.labels filters on {name!r}, which does not exist "
                f"in {repo}"
            )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--strict",
        action="store_true",
        help="treat a missing validation dependency as a failure",
    )
    parser.add_argument(
        "--repo",
        default=os.environ.get("GITHUB_REPOSITORY", DEFAULT_REPO),
        help="repository to check labels against (owner/repo)",
    )
    args = parser.parse_args()

    try:
        with open(CONFIG) as handle:
            config = yaml.load(handle, Loader=UniqueKeyLoader)
    except FileNotFoundError:
        print(f"::error::{CONFIG} not found", file=sys.stderr)
        return 1
    except yaml.YAMLError as exc:
        print(f"::error file={CONFIG}::invalid YAML: {exc}", file=sys.stderr)
        return 1

    if not isinstance(config, dict):
        print(f"::error file={CONFIG}::expected a YAML mapping", file=sys.stderr)
        return 1

    if config.get("version") != SUPPORTED_VERSION:
        error(
            f"only CodeRabbit configuration version {SUPPORTED_VERSION} is "
            f"supported, got {config.get('version')!r}"
        )
        return 1

    structure_valid = check_structure(config)
    check_schema(config, args.strict)
    if structure_valid:
        check_labels(config, args.repo, args.strict)

    print(
        f"{CONFIG}: {len(declared_labels(config)) if structure_valid else 0} "
        "labels declared, "
        f"{len(errors)} errors, {len(warnings)} warnings"
    )
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
