#!/usr/bin/env python3
"""Verify one fixed CLI-control-plane release pair from public references.

The script follows ADM-C-74 without a source checkout, kubeconfig or any
publication credential: it reads the pair and control-plane manifests by
digest, checks the official repositories, OCI format, strict JSON documents,
the authoritative ledger binding at github.com/tsic404/kos refs/heads/release-pairs
and the complete control-plane platform set, and only then downloads, verifies
and executes the local CLI to compare its embedded capability index. Any
failure exits non-zero before the CLI runs. With --candidate it performs the
same artifact checks for an unregistered pre-promotion candidate, skips only
the formal ledger ID binding, and reports candidate rather than formal pass.
"""

import argparse
import hashlib
import json
import os
import platform
import re
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

PAIR_REPOSITORY = "ghcr.io/tsic404/kosadm"
CONTROL_PLANE_REPOSITORY = "ghcr.io/tsic404/kos-control-plane"
LEDGER_REPOSITORY = "tsic404/kos"
LEDGER_BRANCH = "release-pairs"
LEDGER_PATH = "release-pairs.json"
PAIR_MANIFEST_MEDIA = "application/vnd.oci.image.manifest.v1+json"
PAIR_ARTIFACT_TYPE = "application/vnd.kos.release-pair.v1"
EMPTY_CONFIG_MEDIA = "application/vnd.oci.empty.v1+json"
EMPTY_CONFIG_DIGEST = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
EMPTY_CONFIG_BYTES = b"{}"
PAIR_LAYER_MEDIA = "application/json"
PAIR_LAYER_NAME = "release-pair.json"
CLI_LAYER_MEDIA = "application/octet-stream"
TITLE_ANNOTATION = "org.opencontainers.image.title"
OCI_MANIFEST = PAIR_MANIFEST_MEDIA
DOCKER_MANIFEST = "application/vnd.docker.distribution.manifest.v2+json"
OCI_INDEX = "application/vnd.oci.image.index.v1+json"
DOCKER_LIST = "application/vnd.docker.distribution.manifest.list.v2+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
DOCKER_CONFIG = "application/vnd.docker.container.image.v1+json"
ATTESTATION_ANNOTATION = "vnd.docker.reference.type"
ATTESTATION_MANIFEST = "attestation-manifest"
DIGEST_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
COMMIT_RE = re.compile(r"^[0-9a-f]{40}$")
RELEASE_ID_RE = re.compile(r"^[A-Za-z0-9._-]+$")
ASSET_RE = re.compile(r"^[A-Za-z0-9._-]+$")


class VerificationError(Exception):
    pass


def fail(message):
    raise VerificationError(message)


def sha256_digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def strict_json(raw, label):
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        fail(f"{label}: not valid UTF-8")

    def no_duplicates(pairs):
        document = {}
        for key, value in pairs:
            if key in document:
                fail(f"{label}: duplicate object member {key!r}")
            document[key] = value
        return document

    def reject_constant(value):
        fail(f"{label}: invalid JSON constant {value}")

    try:
        return json.loads(text, object_pairs_hook=no_duplicates, parse_constant=reject_constant)
    except VerificationError:
        raise
    except json.JSONDecodeError as error:
        fail(f"{label}: invalid JSON: {error}")


def require_object(value, label):
    if not isinstance(value, dict):
        fail(f"{label}: expected a JSON object")
    return value


def require_list(value, label, non_empty=False):
    if not isinstance(value, list):
        fail(f"{label}: expected a JSON array")
    if non_empty and len(value) == 0:
        fail(f"{label}: expected a non-empty JSON array")
    return value


def require_members(value, label, required, optional=()):
    object_ = require_object(value, label)
    allowed = set(required) | set(optional)
    for key in required:
        if key not in object_:
            fail(f"{label}: missing member {key!r}")
    for key in object_:
        if key not in allowed:
            fail(f"{label}: unexpected member {key!r}")
    return object_


def require_string(value, label):
    if not isinstance(value, str):
        fail(f"{label}: expected a string")
    return value


def require_int_one(value, label):
    if type(value) is not int or value != 1:
        fail(f"{label}: expected the integer 1")
    return value


def require_schema_version_two(value, label):
    if type(value) is not int or value != 2:
        fail(f"{label}: expected schemaVersion 2")
    return value


def require_size(value, label, positive=False):
    if type(value) is not int or value < 0 or (positive and value == 0):
        fail(f"{label}: expected a non-negative integer size")
    return value


def validate_digest(value, label):
    text = require_string(value, label)
    if not DIGEST_RE.match(text):
        fail(f"{label}: {text!r} is not sha256:<64 lowercase hex>")
    return text


def http_get(url, headers=None, token=None):
    request = urllib.request.Request(url, headers=headers or {})
    if token:
        request.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(request) as response:
            return response.status, {key.lower(): value for key, value in response.headers.items()}, response.read()
    except urllib.error.HTTPError as error:
        fail(f"GET {url}: status {error.code}")
    except urllib.error.URLError as error:
        fail(f"GET {url}: {error.reason}")


def resolve_ledger_commit(api_base):
    url = f"{api_base.rstrip('/')}/repos/{LEDGER_REPOSITORY}/git/ref/heads/{LEDGER_BRANCH}"
    status, _, body = http_get(url, {"Accept": "application/vnd.github+json"})
    if status != 200:
        fail(f"read {LEDGER_REPOSITORY} {LEDGER_BRANCH} branch head: status {status}")
    ref = require_object(strict_json(body, "ledger branch ref"), "ledger branch ref")
    ref_name = require_string(ref.get("ref"), "ledger branch ref.ref")
    if ref_name != f"refs/heads/{LEDGER_BRANCH}":
        fail(f"{LEDGER_REPOSITORY} returned {ref_name!r}, want refs/heads/{LEDGER_BRANCH}")
    target = require_object(ref.get("object"), "ledger branch ref.object")
    if require_string(target.get("type"), "ledger branch ref.object.type") != "commit":
        fail(f"{LEDGER_REPOSITORY} {LEDGER_BRANCH} head is not a commit")
    commit = require_string(target.get("sha"), "ledger branch ref.object.sha")
    if not COMMIT_RE.match(commit):
        fail(f"{LEDGER_REPOSITORY} {LEDGER_BRANCH} head {commit!r} is not a full 40-character lowercase commit")
    return commit


def registry_token(registry_base, repository):
    query = urllib.parse.urlencode({"service": "ghcr.io", "scope": f"repository:{repository}:pull"})
    _, _, body = http_get(f"{registry_base.rstrip('/')}/token?{query}")
    document = require_object(strict_json(body, "registry token"), "registry token")
    token = document.get("token") or document.get("access_token")
    if not isinstance(token, str) or token == "":
        fail("registry token response carried no token")
    return token


def fetch_manifest(registry_base, repository, digest, token):
    accept = ", ".join([OCI_MANIFEST, DOCKER_MANIFEST, OCI_INDEX, DOCKER_LIST])
    status, headers, body = http_get(
        f"{registry_base.rstrip('/')}/v2/{repository}/manifests/{digest}",
        {"Accept": accept},
        token,
    )
    if status != 200:
        fail(f"manifest {repository}@{digest}: status {status}")
    if sha256_digest(body) != digest:
        fail(f"manifest {repository}@{digest}: content digest is {sha256_digest(body)}")
    media_type = headers.get("content-type", "").split(";")[0].strip()
    return media_type, body


def fetch_blob(registry_base, repository, digest, size, token, label):
    status, _, body = http_get(f"{registry_base.rstrip('/')}/v2/{repository}/blobs/{digest}", token=token)
    if status != 200:
        fail(f"{label} {digest}: status {status}")
    if len(body) != size:
        fail(f"{label} {digest}: length {len(body)} disagrees with descriptor size {size}")
    if sha256_digest(body) != digest:
        fail(f"{label} {digest}: content digest is {sha256_digest(body)}")
    return body


def parse_ledger(raw):
    document = require_members(
        strict_json(raw, "release-pairs.json"),
        "release-pairs.json",
        ["schemaVersion", "releases"],
    )
    require_int_one(document["schemaVersion"], "release-pairs.json schemaVersion")
    releases = require_list(document["releases"], "release-pairs.json releases")
    seen = set()
    parsed = []
    for index, raw_release in enumerate(releases):
        label = f"release-pairs.json release[{index}]"
        release = require_members(raw_release, label, ["releaseId", "pairDigest"])
        release_id = require_string(release["releaseId"], f"{label}.releaseId")
        if not RELEASE_ID_RE.match(release_id):
            fail(f"{label}.releaseId is not an allowed identifier")
        if release_id in seen:
            fail(f"{label}.releaseId {release_id!r} appears more than once")
        seen.add(release_id)
        pair_digest = validate_digest(release["pairDigest"], f"{label}.pairDigest")
        parsed.append((release_id, pair_digest))
    return parsed


def parse_pair(raw):
    document = require_members(
        strict_json(raw, PAIR_LAYER_NAME),
        PAIR_LAYER_NAME,
        ["schemaVersion", "releaseId", "controlPlaneImage", "indexSha256", "cli"],
    )
    require_int_one(document["schemaVersion"], f"{PAIR_LAYER_NAME} schemaVersion")
    release_id = require_string(document["releaseId"], f"{PAIR_LAYER_NAME} releaseId")
    if not RELEASE_ID_RE.match(release_id):
        fail(f"{PAIR_LAYER_NAME}: releaseId {release_id!r} is not an allowed identifier")
    control_plane_image = require_string(document["controlPlaneImage"], f"{PAIR_LAYER_NAME} controlPlaneImage")
    if control_plane_image.count("@") != 1:
        fail(f"{PAIR_LAYER_NAME}: controlPlaneImage {control_plane_image!r} is not repository@sha256:<digest>")
    control_plane_repo, control_plane_digest = control_plane_image.split("@", 1)
    if control_plane_repo != CONTROL_PLANE_REPOSITORY:
        fail(
            f"{PAIR_LAYER_NAME}: controlPlaneImage repository {control_plane_repo!r} "
            f"is not the official {CONTROL_PLANE_REPOSITORY}"
        )
    validate_digest(control_plane_digest, f"{PAIR_LAYER_NAME} controlPlaneImage digest")
    index_sha256 = require_string(document["indexSha256"], f"{PAIR_LAYER_NAME} indexSha256")
    if not HEX64_RE.match(index_sha256):
        fail(f"{PAIR_LAYER_NAME}: indexSha256 is not 64 lowercase hex characters")
    raw_cli = require_list(document["cli"], f"{PAIR_LAYER_NAME} cli", non_empty=True)
    clis = []
    seen_platforms = set()
    seen_assets = set()
    for index, raw_entry in enumerate(raw_cli):
        label = f"{PAIR_LAYER_NAME} cli[{index}]"
        entry = require_members(raw_entry, label, ["goos", "goarch", "asset", "sha256"])
        goos = require_string(entry["goos"], f"{label}.goos")
        goarch = require_string(entry["goarch"], f"{label}.goarch")
        if goos != "linux" or goarch not in ("amd64", "arm64"):
            fail(f"{label}: platform {goos}/{goarch} is not supported by release pair v1")
        if (goos, goarch) in seen_platforms:
            fail(f"{label}: platform {goos}/{goarch} appears more than once")
        seen_platforms.add((goos, goarch))
        asset = require_string(entry["asset"], f"{label}.asset")
        if asset in ("", ".", "..", PAIR_LAYER_NAME) or not ASSET_RE.match(asset):
            fail(f"{label}: asset {asset!r} is not an allowed unique file name")
        if asset in seen_assets:
            fail(f"{label}: asset {asset!r} appears more than once")
        seen_assets.add(asset)
        sha256 = require_string(entry["sha256"], f"{label}.sha256")
        if not HEX64_RE.match(sha256):
            fail(f"{label}: sha256 is not 64 lowercase hex characters")
        clis.append({"goos": goos, "goarch": goarch, "asset": asset, "sha256": sha256})
    return {
        "releaseId": release_id,
        "controlPlaneImage": control_plane_image,
        "controlPlaneRepo": control_plane_repo,
        "controlPlaneDigest": control_plane_digest,
        "indexSha256": index_sha256,
        "cli": clis,
    }


def parse_descriptor(value, label, require_title=False, allow_platform=False):
    object_ = require_object(value, label)
    optional = []
    if allow_platform:
        optional.append("platform")
        optional.append("annotations")
    if require_title:
        optional.append("annotations")
    require_members(object_, label, ["mediaType", "digest", "size"], optional)
    media_type = require_string(object_["mediaType"], f"{label}.mediaType")
    digest = validate_digest(object_["digest"], f"{label}.digest")
    size = require_size(object_["size"], f"{label}.size")
    title = ""
    annotations = {}
    if "annotations" in object_:
        raw_annotations = require_object(object_["annotations"], f"{label}.annotations")
        for key, item in raw_annotations.items():
            annotations[key] = require_string(item, f"{label}.annotations[{key!r}]")
        if require_title:
            if set(annotations) != {TITLE_ANNOTATION}:
                fail(f"{label}.annotations: must carry exactly {TITLE_ANNOTATION}")
            title = annotations[TITLE_ANNOTATION]
            if title in ("", ".", "..") or not ASSET_RE.match(title):
                fail(f"{label}: title {title!r} is not an allowed layer name")
        elif TITLE_ANNOTATION in annotations:
            fail(f"{label}: config descriptor must not carry a title annotation")
    elif require_title:
        fail(f"{label}: layer carries no {TITLE_ANNOTATION} annotation")
    platform_ = None
    if "platform" in object_:
        raw_platform = require_members(object_["platform"], f"{label}.platform", ["os", "architecture"], ["variant"])
        variant = raw_platform.get("variant", "")
        if variant is None:
            variant = ""
        variant = require_string(variant, f"{label}.platform.variant")
        platform_ = {
            "os": require_string(raw_platform["os"], f"{label}.platform.os"),
            "architecture": require_string(raw_platform["architecture"], f"{label}.platform.architecture"),
            "variant": variant,
        }
    return {
        "mediaType": media_type,
        "digest": digest,
        "size": size,
        "title": title,
        "annotations": annotations,
        "platform": platform_,
    }


def canonical_platform(os_name, architecture, variant):
    if os_name != "linux":
        return None
    if architecture == "amd64" and variant in ("", "v1"):
        return ("linux", "amd64")
    if architecture == "arm64" and variant in ("", "v8"):
        return ("linux", "arm64")
    return None


def read_image_config(registry_base, repository, descriptor, token, label):
    if descriptor["mediaType"] not in (OCI_CONFIG, DOCKER_CONFIG):
        fail(f"{label}: config media type {descriptor['mediaType']!r} is not an image config")
    raw = fetch_blob(registry_base, repository, descriptor["digest"], descriptor["size"], token, label)
    document = require_object(strict_json(raw, label), label)
    os_name = require_string(document.get("os"), f"{label}.os")
    architecture = require_string(document.get("architecture"), f"{label}.architecture")
    variant = document.get("variant", "")
    if variant is None:
        variant = ""
    variant = require_string(variant, f"{label}.variant")
    platform_ = canonical_platform(os_name, architecture, variant)
    if platform_ is None:
        fail(f"{label}: platform {os_name}/{architecture} variant {variant!r} is not supported by release pair v1")
    return platform_


def read_control_plane_platforms(registry_base, pair):
    repository = "tsic404/kos-control-plane"
    digest = pair["controlPlaneDigest"]
    token = registry_token(registry_base, repository)
    media_type, raw = fetch_manifest(registry_base, repository, digest, token)
    if media_type not in (OCI_MANIFEST, DOCKER_MANIFEST, OCI_INDEX, DOCKER_LIST):
        fail(f"control-plane manifest {digest}: media type {media_type!r} is not an image manifest or index")
    document = require_object(strict_json(raw, "control-plane manifest"), "control-plane manifest")
    if media_type in (OCI_MANIFEST, DOCKER_MANIFEST):
        require_members(
            document,
            "control-plane manifest",
            ["schemaVersion", "config", "layers"],
            ["mediaType", "annotations"],
        )
        require_schema_version_two(document["schemaVersion"], "control-plane manifest schemaVersion")
        if "mediaType" in document and document["mediaType"] != media_type:
            fail("control-plane manifest: body mediaType disagrees with the response media type")
        config_descriptor = parse_descriptor(document["config"], "control-plane config descriptor")
        platform_ = read_image_config(registry_base, repository, config_descriptor, token, "control-plane config")
        return {platform_}
    require_members(
        document,
        "control-plane index",
        ["schemaVersion", "manifests"],
        ["mediaType", "annotations"],
    )
    require_schema_version_two(document["schemaVersion"], "control-plane index schemaVersion")
    if "mediaType" in document and document["mediaType"] != media_type:
        fail("control-plane index: body mediaType disagrees with the response media type")
    descriptors = require_list(document["manifests"], "control-plane index manifests", non_empty=True)
    platforms = set()
    for index, raw_descriptor in enumerate(descriptors):
        label = f"control-plane index manifests[{index}]"
        descriptor = parse_descriptor(raw_descriptor, label, allow_platform=True)
        if descriptor["platform"] is None:
            fail(f"{label}: descriptor carries no platform")
        platform_ = descriptor["platform"]
        annotations = descriptor["annotations"]
        is_attestation = (
            annotations.get(ATTESTATION_ANNOTATION) == ATTESTATION_MANIFEST
            and platform_["os"] == "unknown"
            and platform_["architecture"] == "unknown"
        )
        if is_attestation:
            continue
        if annotations.get(ATTESTATION_ANNOTATION) == ATTESTATION_MANIFEST:
            fail(f"{label}: marked {ATTESTATION_MANIFEST} but is not an unknown/unknown platform")
        if descriptor["mediaType"] not in (OCI_MANIFEST, DOCKER_MANIFEST):
            fail(f"{label}: media type {descriptor['mediaType']!r} is not an image manifest")
        canonical = canonical_platform(platform_["os"], platform_["architecture"], platform_["variant"])
        if canonical is None:
            fail(
                f"{label}: platform {platform_['os']}/{platform_['architecture']} "
                f"variant {platform_['variant']!r} is not supported by release pair v1"
            )
        if canonical in platforms:
            fail(f"{label}: platform {canonical[0]}/{canonical[1]} appears more than once")
        child_media_type, child_raw = fetch_manifest(registry_base, repository, descriptor["digest"], token)
        if child_media_type != "" and child_media_type != descriptor["mediaType"]:
            fail(f"{label}: child content type {child_media_type!r} disagrees with descriptor media type")
        if len(child_raw) != descriptor["size"]:
            fail(f"{label}: child manifest length disagrees with descriptor size")
        child = require_object(strict_json(child_raw, f"{label} manifest"), f"{label} manifest")
        require_members(
            child,
            f"{label} manifest",
            ["schemaVersion", "config", "layers"],
            ["mediaType", "annotations"],
        )
        require_schema_version_two(child["schemaVersion"], f"{label} manifest schemaVersion")
        if "manifests" in child:
            fail(f"{label}: child manifest is a nested index")
        config_descriptor = parse_descriptor(child["config"], f"{label} config descriptor")
        config_platform = read_image_config(registry_base, repository, config_descriptor, token, f"{label} config")
        if config_platform != canonical:
            fail(f"{label}: descriptor platform {canonical[0]}/{canonical[1]} disagrees with config platform {config_platform[0]}/{config_platform[1]}")
        platforms.add(canonical)
    if not platforms:
        fail("control-plane index covers no supported platform")
    return platforms


def verify_pair(args):
    if not DIGEST_RE.match(args.manifest_digest):
        fail(f"--manifest-digest {args.manifest_digest!r} is not sha256:<64 lowercase hex>")
    registry_base = args.registry_base

    token = registry_token(registry_base, "tsic404/kosadm")
    media_type, manifest_raw = fetch_manifest(registry_base, "tsic404/kosadm", args.manifest_digest, token)
    if media_type != PAIR_MANIFEST_MEDIA:
        fail(f"pair manifest media type {media_type!r} is not {PAIR_MANIFEST_MEDIA}")
    manifest = require_members(
        strict_json(manifest_raw, "pair manifest"),
        "pair manifest",
        ["schemaVersion", "artifactType", "config", "layers"],
        ["mediaType", "annotations"],
    )
    require_schema_version_two(manifest["schemaVersion"], "pair manifest schemaVersion")
    if "mediaType" in manifest and manifest["mediaType"] != PAIR_MANIFEST_MEDIA:
        fail(f"pair manifest: mediaType {manifest['mediaType']!r} is not {PAIR_MANIFEST_MEDIA}")
    if require_string(manifest["artifactType"], "pair manifest artifactType") != PAIR_ARTIFACT_TYPE:
        fail(f"pair manifest: artifactType is not {PAIR_ARTIFACT_TYPE}")
    if "annotations" in manifest:
        for key, item in require_object(manifest["annotations"], "pair manifest annotations").items():
            require_string(item, f"pair manifest annotations[{key!r}]")

    config_descriptor = parse_descriptor(manifest["config"], "pair config descriptor")
    if (
        config_descriptor["mediaType"] != EMPTY_CONFIG_MEDIA
        or config_descriptor["digest"] != EMPTY_CONFIG_DIGEST
        or config_descriptor["size"] != len(EMPTY_CONFIG_BYTES)
    ):
        fail("pair manifest config is not the empty OCI config {}")
    config_bytes = fetch_blob(
        registry_base,
        "tsic404/kosadm",
        config_descriptor["digest"],
        config_descriptor["size"],
        token,
        "pair config",
    )
    if config_bytes != EMPTY_CONFIG_BYTES:
        fail(f"pair config bytes are {config_bytes!r}, want {EMPTY_CONFIG_BYTES!r}")

    raw_layers = require_list(manifest["layers"], "pair manifest layers", non_empty=True)
    layers = []
    titles = set()
    pair_layers = 0
    for index, raw_layer in enumerate(raw_layers):
        label = f"pair manifest layers[{index}]"
        layer = parse_descriptor(raw_layer, label, require_title=True)
        validate_size = layer["size"]
        if validate_size <= 0:
            fail(f"{label}: layer size must be positive")
        title = layer["title"]
        if title in titles:
            fail(f"{label}: layer title {title!r} appears more than once")
        titles.add(title)
        if title == PAIR_LAYER_NAME:
            pair_layers += 1
            if layer["mediaType"] != PAIR_LAYER_MEDIA:
                fail(f"{label}: {PAIR_LAYER_NAME} media type {layer['mediaType']!r} is not {PAIR_LAYER_MEDIA}")
        elif layer["mediaType"] != CLI_LAYER_MEDIA:
            fail(f"{label}: CLI layer media type {layer['mediaType']!r} is not {CLI_LAYER_MEDIA}")
        layers.append(layer)
    if pair_layers != 1:
        fail(f"pair manifest carries {pair_layers} {PAIR_LAYER_NAME} layers, want exactly one")
    pair_layer = next(layer for layer in layers if layer["title"] == PAIR_LAYER_NAME)
    pair_raw = fetch_blob(
        registry_base,
        "tsic404/kosadm",
        pair_layer["digest"],
        pair_layer["size"],
        token,
        f"pair layer {PAIR_LAYER_NAME}",
    )
    pair = parse_pair(pair_raw)

    # Full bidirectional mapping between the manifest's layers and cli.
    if len(layers) != len(pair["cli"]) + 1:
        fail(
            f"pair manifest carries {len(layers)} layers but release-pair.json declares "
            f"{len(pair['cli'])} CLI assets plus {PAIR_LAYER_NAME}"
        )
    layer_by_title = {layer["title"]: layer for layer in layers}
    cli_by_asset = {entry["asset"]: entry for entry in pair["cli"]}
    for asset, entry in cli_by_asset.items():
        layer = layer_by_title.get(asset)
        if layer is None:
            fail(f"pair manifest carries no layer for asset {asset!r}")
        if layer["mediaType"] != CLI_LAYER_MEDIA:
            fail(f"pair layer {asset!r} media type {layer['mediaType']!r} is not {CLI_LAYER_MEDIA}")
        if layer["digest"] != "sha256:" + entry["sha256"]:
            fail(f"pair layer {asset!r} descriptor digest disagrees with release-pair.json sha256")
    for title in layer_by_title:
        if title != PAIR_LAYER_NAME and title not in cli_by_asset:
            fail(f"pair manifest carries unexpected layer {title!r} not declared by release-pair.json")

    ledger_commit = None
    if not args.candidate:
        # The authoritative ledger is read at one fixed commit and must bind
        # the pair's releaseId to this exact pair manifest digest.
        ledger_commit = resolve_ledger_commit(args.api_base)
        ledger_url = (
            f"{args.raw_base.rstrip('/')}/{LEDGER_REPOSITORY}/{ledger_commit}/{LEDGER_PATH}"
        )
        _, _, ledger_raw = http_get(ledger_url)
        releases = parse_ledger(ledger_raw)
        matches = [digest for release_id, digest in releases if release_id == pair["releaseId"]]
        if len(matches) != 1:
            fail(f"release-pairs.json binds releaseId {pair['releaseId']!r} {len(matches)} times, want exactly once")
        if matches[0] != args.manifest_digest:
            fail(
                f"release-pairs.json binds releaseId {pair['releaseId']!r} to {matches[0]}, "
                f"not to this pair manifest {args.manifest_digest}"
            )

    # The control plane's actual platform set must equal the manifest's cli set.
    control_plane_platforms = read_control_plane_platforms(registry_base, pair)
    declared_platforms = {(entry["goos"], entry["goarch"]) for entry in pair["cli"]}
    if control_plane_platforms != declared_platforms:
        fail(
            f"control-plane image covers platforms {sorted(control_plane_platforms)} "
            f"but release-pair.json declares {sorted(declared_platforms)}"
        )

    local_platform = local_platform_name()
    local_entries = [
        entry for entry in pair["cli"]
        if (entry["goos"], entry["goarch"]) == local_platform
    ]
    if len(local_entries) != 1:
        fail(
            f"release-pair.json carries no CLI for local platform "
            f"{local_platform[0]}/{local_platform[1]}"
        )
    local_entry = local_entries[0]
    asset = local_entry["asset"]
    layer = layer_by_title.get(asset)
    if layer is None:
        fail(f"pair manifest carries no layer for asset {asset!r}")
    if layer["digest"] != "sha256:" + local_entry["sha256"]:
        fail(f"pair layer {asset!r} descriptor digest disagrees with release-pair.json sha256")
    cli_bytes = fetch_blob(
        registry_base,
        "tsic404/kosadm",
        layer["digest"],
        layer["size"],
        token,
        f"CLI layer {asset}",
    )
    if hashlib.sha256(cli_bytes).hexdigest() != local_entry["sha256"]:
        fail(f"CLI layer {asset!r} bytes do not match release-pair.json sha256")

    # Only after every check above does the downloaded binary execute.
    with tempfile.TemporaryDirectory(prefix="kosadm-verify-") as work:
        binary_path = os.path.join(work, asset)
        with open(binary_path, "wb") as binary:
            binary.write(cli_bytes)
        os.chmod(binary_path, 0o700)
        completed = subprocess.run(
            [binary_path, "capability-index", "--output", "json"],
            cwd=work,
            capture_output=True,
            check=False,
        )
        if completed.returncode != 0:
            fail(
                f"downloaded CLI exited {completed.returncode}: "
                f"{completed.stderr.decode('utf-8', 'replace').strip()}"
            )
        exported = completed.stdout
    if hashlib.sha256(exported).hexdigest() != pair["indexSha256"]:
        fail("exported index sha256 disagrees with release-pair.json indexSha256")
    index = require_list(strict_json(exported, "exported index"), "exported index")
    seen = set()
    target_support = []
    for position, raw_record in enumerate(index):
        label = f"exported index[{position}]"
        record = require_members(raw_record, label, ["digest", "shared-class-delete-approvals/v1"])
        digest = validate_digest(record["digest"], f"{label}.digest")
        if digest in seen:
            fail(f"exported index carries digest {digest} more than once")
        seen.add(digest)
        support = record["shared-class-delete-approvals/v1"]
        if type(support) is not bool:
            fail(f"{label}: shared-class-delete-approvals/v1 is not a boolean")
        if digest == pair["controlPlaneDigest"]:
            target_support.append(support)
    if len(target_support) != 1:
        fail(
            f"exported index carries the target digest {pair['controlPlaneDigest']} "
            f"{len(target_support)} times, want exactly once"
        )
    if target_support[0] is not True:
        fail(f"exported index marks the target digest {pair['controlPlaneDigest']} false")

    output_cli = ""
    output_pair = ""
    if args.output_dir:
        try:
            os.makedirs(args.output_dir, exist_ok=True)
            output_pair = os.path.join(args.output_dir, PAIR_LAYER_NAME)
            output_cli = os.path.join(args.output_dir, asset)
            with open(output_pair, "wb") as pair_file:
                pair_file.write(pair_raw)
            with open(output_cli, "wb") as cli_file:
                cli_file.write(cli_bytes)
            os.chmod(output_cli, 0o700)
        except OSError as error:
            fail(f"write verified artifacts to {args.output_dir}: {error}")

    print(f"pair: {PAIR_REPOSITORY}@{args.manifest_digest}")
    print(f"releaseId: {pair['releaseId']}")
    if args.candidate:
        print("ledgerBinding: skipped (pre-promotion candidate)")
    else:
        print(f"ledgerRepository: github.com/{LEDGER_REPOSITORY}")
        print(f"ledgerBranch: refs/heads/{LEDGER_BRANCH}")
        print(f"ledgerCommit: {ledger_commit}")
    print(f"controlPlaneImage: {pair['controlPlaneImage']}")
    print(
        "controlPlanePlatforms: "
        + ", ".join(f"{goos}/{goarch}" for goos, goarch in sorted(control_plane_platforms))
    )
    print(f"localCLI: {asset} sha256:{local_entry['sha256']}")
    print(f"indexSha256: {pair['indexSha256']}")
    if args.output_dir:
        print(f"outputDir: {args.output_dir}")
        print(f"outputCLI: {output_cli}")
        print(f"outputPair: {output_pair}")
    if args.candidate:
        print("verdict: candidate pair verification passed (not formal)")
    else:
        print("verdict: formal pair verification passed")


def local_platform_name():
    system = platform.system()
    machine = platform.machine()
    if system != "Linux":
        fail(f"unsupported host {system}/{machine}: verification requires Linux")
    if machine in ("x86_64", "AMD64"):
        return ("linux", "amd64")
    if machine in ("aarch64", "arm64", "ARM64"):
        return ("linux", "arm64")
    fail(f"unsupported host architecture {machine}")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest-digest", required=True, help="fixed pair OCI manifest digest")
    parser.add_argument(
        "--candidate",
        action="store_true",
        help="verify an unregistered pre-promotion candidate without the formal ledger ID binding",
    )
    parser.add_argument(
        "--output-dir",
        default="",
        help="write verified release-pair.json and local CLI bytes to this directory after all checks pass",
    )
    parser.add_argument("--registry-base", default="https://ghcr.io", help=argparse.SUPPRESS)
    parser.add_argument(
        "--raw-base",
        default="https://raw.githubusercontent.com",
        help=argparse.SUPPRESS,
    )
    parser.add_argument(
        "--api-base",
        default="https://api.github.com",
        help=argparse.SUPPRESS,
    )
    args = parser.parse_args(argv)
    try:
        verify_pair(args)
    except VerificationError as error:
        print(f"verify-release-pair: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
