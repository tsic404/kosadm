#!/bin/sh
# Assembles one KOS release's install inputs: the lifecycle CLI, the
# control-plane image, the node-agent image and the object definitions. The
# checkouts must be clean so the recorded commits reproduce what was built.
# --push sends both images to the registry and binds the manifest digest each
# push reports; --finalize records the final CLI built after the control-plane
# digest is registered in the embedded capability index.
set -eu

self_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
sha256sum=${SHA256SUM:-sha256sum}

usage() {
  cat <<'EOF'
Usage:
  hack/release.sh --version <tag> --registry <host[:port]> [options]
  hack/release.sh --finalize <pre-release.json> [options]

Release options:
  --version <tag>       release version used as the image tag (required)
  --registry <host>     registry prefix the installation pulls from (required)
  --push-registry <h>   address the Docker daemon pushes to; defaults to --registry
  --kosd <dir>          kosd checkout (default ../kosd)
  --node <dir>          kos-node checkout (default ../kos-node)
  --output <file>       release manifest path (default ./release-<version>.json)
  --push                push both images and record digest-pinned references

Finalize options:
  --finalize <file>     pre-release manifest to finalize; builds bin/kosadm from
                        the clean kosadm checkout and verifies that the
                        control-plane digest is registered in
                        pkg/install/capability_index.json
  --output <file>       final manifest path (default ./release-<version>-final.json)
  --version <tag>       optional; must match the pre-release manifest
  --registry <host>     optional; must match the pre-release image prefix
  --kosd <dir>          kosd checkout (default ../kosd)
  --node <dir>          kos-node checkout (default ../kos-node)

  -h, --help            show this text
EOF
}

version=
registry=
push_registry=
kosd_dir=$self_dir/../kosd
node_dir=$self_dir/../kos-node
output=
push=0
finalize=

while [ $# -gt 0 ]; do
  case "$1" in
    --version) [ $# -ge 2 ] || { usage >&2; exit 2; }; version=$2; shift 2 ;;
    --registry) [ $# -ge 2 ] || { usage >&2; exit 2; }; registry=$2; shift 2 ;;
    --push-registry) [ $# -ge 2 ] || { usage >&2; exit 2; }; push_registry=$2; shift 2 ;;
    --kosd) [ $# -ge 2 ] || { usage >&2; exit 2; }; kosd_dir=$2; shift 2 ;;
    --node) [ $# -ge 2 ] || { usage >&2; exit 2; }; node_dir=$2; shift 2 ;;
    --output) [ $# -ge 2 ] || { usage >&2; exit 2; }; output=$2; shift 2 ;;
    --push) push=1; shift ;;
    --finalize) [ $# -ge 2 ] || { usage >&2; exit 2; }; finalize=$2; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

require_clean() {
  if [ -n "$(git -C "$1" status --porcelain)" ]; then
    fail "$1 has uncommitted changes; a release input must name clean commits"
  fi
}

sha256_file() {
  # SHA256SUM may name a command with arguments, such as "shasum -a 256".
  $sha256sum "$1"
}

require_hex64() {
  value=$1
  label=$2
  case "$value" in
    *[!0-9a-f]*|'') fail "unexpected $label checksum: $value" ;;
  esac
  [ "${#value}" -eq 64 ] || fail "unexpected $label checksum: $value"
}

tmp_dir=
tmp_manifest=
tx_dir=
tx_active=0
tx_cli_path=
tx_output=
tx_had_cli=0
tx_had_manifest=0
tx_previous_cli=
tx_previous_manifest=
tx_cli_started=0
tx_manifest_started=0
keep_tx_dir=0
rollback_failed=0

restore_file() {
  restore_backup=$1
  restore_target=$2
  restore_label=$3
  restore_dir=$(dirname -- "$restore_target")
  restore_tmp=$(mktemp "$restore_dir/.kos-release-restore.XXXXXX") || {
    echo "failed to restore the previous $restore_label at $restore_target; the backup remains at $restore_backup" >&2
    return 1
  }
  if cp -p "$restore_backup" "$restore_tmp" &&
    mv -f "$restore_tmp" "$restore_target"; then
    return 0
  fi
  rm -f "$restore_tmp" 2>/dev/null || true
  echo "failed to restore the previous $restore_label at $restore_target; the backup remains at $restore_backup" >&2
  return 1
}

rollback_transaction() {
  rollback_failed=0
  if [ "$tx_manifest_started" = 1 ]; then
    if [ "$tx_had_manifest" = 1 ]; then
      restore_file "$tx_previous_manifest" "$tx_output" "release manifest" ||
        rollback_failed=1
    elif ! rm -f "$tx_output" 2>/dev/null; then
      echo "failed to remove the new release manifest at $tx_output" >&2
      rollback_failed=1
    fi
  fi
  if [ "$tx_cli_started" = 1 ]; then
    if [ "$tx_had_cli" = 1 ]; then
      restore_file "$tx_previous_cli" "$tx_cli_path" "kosadm binary" ||
        rollback_failed=1
    elif ! rm -f "$tx_cli_path" 2>/dev/null; then
      echo "failed to remove the new kosadm binary at $tx_cli_path" >&2
      rollback_failed=1
    fi
  fi
  tx_active=0
  if [ "$rollback_failed" = 1 ]; then
    keep_tx_dir=1
    echo "rollback could not restore the previous release inputs; backups remain in $tx_dir" >&2
    if [ "$tx_had_cli" = 1 ]; then
      echo "  previous kosadm binary: $tx_previous_cli" >&2
    fi
    if [ "$tx_had_manifest" = 1 ]; then
      echo "  previous release manifest: $tx_previous_manifest" >&2
    fi
    return 1
  fi
  return 0
}

cleanup_resources() {
  [ -z "$tmp_manifest" ] || rm -f "$tmp_manifest" 2>/dev/null || true
  [ -z "$tmp_dir" ] || rm -rf "$tmp_dir" 2>/dev/null || true
  if [ "$keep_tx_dir" = 0 ] && [ -n "$tx_dir" ]; then
    rm -rf "$tx_dir" 2>/dev/null || true
  fi
}

on_exit() {
  exit_status=$?
  trap - EXIT HUP INT TERM
  if [ "$tx_active" = 1 ] && ! rollback_transaction; then
    keep_tx_dir=1
    [ "$exit_status" != 0 ] || exit_status=1
  fi
  cleanup_resources
  exit "$exit_status"
}

on_signal() {
  signal_name=$1
  trap - EXIT HUP INT TERM
  if [ "$tx_active" = 1 ]; then
    echo "received SIG$signal_name during release commit; restoring the previous CLI and manifest" >&2
    if rollback_transaction; then
      echo "the previous CLI and manifest were restored" >&2
    else
      keep_tx_dir=1
    fi
  fi
  cleanup_resources
  case "$signal_name" in
    HUP) exit 129 ;;
    INT) exit 130 ;;
    *) exit 143 ;;
  esac
}
trap on_exit EXIT
trap 'on_signal HUP' HUP
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/kos-release.XXXXXX") ||
  fail "cannot create a temporary directory"

# definitions_digest hashes the exact entries the installer reads from the
# object-definition directory: every non-directory .yaml and .yml file.
definitions_digest() {
  crd_dir=$1
  raw_file=$tmp_dir/crd-files
  list_file=$tmp_dir/crd-sorted
  hash_file=$tmp_dir/crd-hashes
  [ -d "$crd_dir" ] || fail "object definition directory not found: $crd_dir"
  find "$crd_dir" -mindepth 1 -maxdepth 1 ! -type d \
    \( -name '*.yaml' -o -name '*.yml' \) -print >"$raw_file" ||
    fail "failed to list object definitions in $crd_dir"
  LC_ALL=C sort "$raw_file" >"$list_file" ||
    fail "failed to sort object definitions in $crd_dir"
  [ -s "$list_file" ] || fail "no object definitions found in $crd_dir"
  : >"$hash_file" || fail "failed to create checksum list in $tmp_dir"
  while IFS= read -r path; do
    line=$(sha256_file "$path") || fail "failed to hash object definition: $path"
    digest=${line%% *}
    require_hex64 "$digest" "object definition $path"
    rel=${path#"$kosd_dir"/}
    printf '%s  %s\n' "$digest" "$rel" >>"$hash_file" ||
      fail "failed to record checksum for $path"
  done <"$list_file"
  total=$(sha256_file "$hash_file") ||
    fail "failed to hash the object definition checksum list"
  total=${total%% *}
  require_hex64 "$total" "object definition list"
  printf '%s\n' "$total"
}

prepare_output() {
  out_dir=$(dirname -- "$1")
  [ -d "$out_dir" ] || fail "output directory not found: $out_dir"
  [ ! -d "$1" ] || fail "output path is a directory: $1"
  tmp_manifest=$(mktemp "$out_dir/.kos-release-manifest.XXXXXX") ||
    fail "cannot write a release manifest in $out_dir"
  chmod 0644 "$tmp_manifest" 2>/dev/null || true
}

physical_path() {
  physical_dir=$(dirname -- "$1")
  physical_base=$(basename -- "$1")
  [ -d "$physical_dir" ] || return 1
  physical_dir=$(CDPATH= cd -P -- "$physical_dir" && pwd -P) || return 1
  physical_target=${physical_dir%/}/$physical_base
  if [ -L "$physical_target" ]; then
    physical_resolved=$(readlink -f -- "$physical_target") || return 1
    [ -n "$physical_resolved" ] || return 1
    printf '%s\n' "$physical_resolved"
  else
    printf '%s\n' "$physical_target"
  fi
}

same_path() {
  left_path=$(physical_path "$1") || return 1
  right_path=$(physical_path "$2") || return 1
  [ "$left_path" = "$right_path" ]
}

prepare_cli_stage() {
  tx_dir=$(mktemp -d "$self_dir/bin/.kos-release-tx.XXXXXX") ||
    fail "cannot create a temporary directory for the kosadm binary"
  cli_candidate=$tx_dir/kosadm
}

begin_transaction() {
  tx_cli_path=$1
  tx_output=$2
  tx_previous_cli=$tx_dir/previous-kosadm
  tx_previous_manifest=$tx_dir/previous-manifest
  tx_had_cli=0
  tx_had_manifest=0
  tx_cli_started=0
  tx_manifest_started=0
  if [ -e "$tx_cli_path" ] || [ -L "$tx_cli_path" ]; then
    if ! cp -p "$tx_cli_path" "$tx_previous_cli"; then
      echo "failed to back up the existing kosadm binary at $tx_cli_path" >&2
      return 1
    fi
    tx_had_cli=1
  fi
  if [ -e "$tx_output" ] || [ -L "$tx_output" ]; then
    if ! cp -p "$tx_output" "$tx_previous_manifest"; then
      echo "failed to back up the existing release manifest at $tx_output" >&2
      return 1
    fi
    tx_had_manifest=1
  fi
  tx_active=1
}

commit_transaction() {
  tx_cli_started=1
  if ! mv -f "$cli_candidate" "$tx_cli_path"; then
    echo "failed to install the kosadm binary at $tx_cli_path" >&2
    return 1
  fi
  tx_manifest_started=1
  if ! mv -f "$tmp_manifest" "$tx_output"; then
    echo "failed to publish the release manifest at $tx_output" >&2
    return 1
  fi
  tmp_manifest=
  tx_active=0
  return 0
}

single_json_field() {
  jq -s -e -r --arg path "$2" '
    if length == 1 then .[0] | getpath($path | split("."))
    else error("expected exactly one JSON document") end
  ' "$1"
}

kosd_dir=$(CDPATH= cd -- "$kosd_dir" && pwd) || fail "kosd checkout not found: $kosd_dir"
node_dir=$(CDPATH= cd -- "$node_dir" && pwd) || fail "kos-node checkout not found: $node_dir"
[ -d "$kosd_dir/config/crd" ] || fail "$kosd_dir/config/crd not found"
[ -f "$node_dir/Dockerfile" ] || fail "$node_dir/Dockerfile not found"

require_clean "$self_dir"
require_clean "$kosd_dir"
require_clean "$node_dir"

adm_commit=$(git -C "$self_dir" rev-parse HEAD)
control_commit=$(git -C "$kosd_dir" rev-parse HEAD)
node_commit=$(git -C "$node_dir" rev-parse HEAD)

if [ -n "$finalize" ]; then
  [ "$push" = 0 ] || fail "--push cannot be used with --finalize"
  [ -z "$push_registry" ] || fail "--push-registry cannot be used with --finalize"
  [ -f "$finalize" ] || fail "pre-release manifest not found: $finalize"
  command -v jq >/dev/null 2>&1 ||
    fail "--finalize requires jq to read the release manifest and capability index"

  jq -s -e '
    def nonempty: if type == "string" then length > 0 else false end;
    def hex64: if type == "string" then test("^[0-9a-f]{64}$") else false end;
    def commit: if type == "string" then test("^[0-9a-f]{40}$") else false end;
    def digest: if type == "string" then test("^sha256:[0-9a-f]{64}$") else false end;
    def versionTag: if type == "string" then test("^[A-Za-z0-9._-]+$") else false end;
    def image:
      type == "object" and
      (.ref | nonempty) and
      (.pinnedRef | nonempty) and
      (.digest | digest);
    length == 1 and (.[0] |
      type == "object" and
      .stage == "pre-release" and
      (.version | versionTag) and
      (.commits | type == "object") and
      (.commits.kosadm | commit) and
      (.commits.kosd | commit) and
      (.commits.kosNode | commit) and
      (.images | type == "object") and
      (.images.controlPlane | image) and
      (.images.nodeAgent | image) and
      (.definitions | type == "object") and
      (.definitions.commit | commit) and
      (.definitions.path == "config/crd") and
      (.definitions.sha256 | hex64)
    )
  ' "$finalize" >/dev/null || fail "not a valid pre-release manifest: $finalize"

  pre_version=$(single_json_field "$finalize" version) ||
    fail "failed to read version from the pre-release manifest: $finalize"
  pre_adm=$(single_json_field "$finalize" commits.kosadm) ||
    fail "failed to read commits.kosadm from the pre-release manifest: $finalize"
  pre_kosd=$(single_json_field "$finalize" commits.kosd) ||
    fail "failed to read commits.kosd from the pre-release manifest: $finalize"
  pre_node=$(single_json_field "$finalize" commits.kosNode) ||
    fail "failed to read commits.kosNode from the pre-release manifest: $finalize"
  pre_cp_ref=$(single_json_field "$finalize" images.controlPlane.ref) ||
    fail "failed to read images.controlPlane.ref from the pre-release manifest: $finalize"
  pre_cp_pin=$(single_json_field "$finalize" images.controlPlane.pinnedRef) ||
    fail "failed to read images.controlPlane.pinnedRef from the pre-release manifest: $finalize"
  pre_cp_digest=$(single_json_field "$finalize" images.controlPlane.digest) ||
    fail "failed to read images.controlPlane.digest from the pre-release manifest: $finalize"
  pre_na_ref=$(single_json_field "$finalize" images.nodeAgent.ref) ||
    fail "failed to read images.nodeAgent.ref from the pre-release manifest: $finalize"
  pre_na_pin=$(single_json_field "$finalize" images.nodeAgent.pinnedRef) ||
    fail "failed to read images.nodeAgent.pinnedRef from the pre-release manifest: $finalize"
  pre_na_digest=$(single_json_field "$finalize" images.nodeAgent.digest) ||
    fail "failed to read images.nodeAgent.digest from the pre-release manifest: $finalize"
  pre_def_commit=$(single_json_field "$finalize" definitions.commit) ||
    fail "failed to read definitions.commit from the pre-release manifest: $finalize"
  pre_def_sha=$(single_json_field "$finalize" definitions.sha256) ||
    fail "failed to read definitions.sha256 from the pre-release manifest: $finalize"

  cp_repo=${pre_cp_ref%":$pre_version"}
  na_repo=${pre_na_ref%":$pre_version"}
  [ "$cp_repo:$pre_version" = "$pre_cp_ref" ] ||
    fail "pre-release control-plane reference $pre_cp_ref must equal <repository>:$pre_version"
  [ "$na_repo:$pre_version" = "$pre_na_ref" ] ||
    fail "pre-release node-agent reference $pre_na_ref must equal <repository>:$pre_version"
  case "$cp_repo" in
    */kos-control-plane) ;;
    *) fail "pre-release control-plane reference $pre_cp_ref must use a /kos-control-plane repository" ;;
  esac
  case "$na_repo" in
    */kos-node) ;;
    *) fail "pre-release node-agent reference $pre_na_ref must use a /kos-node repository" ;;
  esac
  cp_registry=${cp_repo%/kos-control-plane}
  na_registry=${na_repo%/kos-node}
  [ -n "$cp_registry" ] ||
    fail "pre-release control-plane reference has no registry prefix: $pre_cp_ref"
  [ -n "$na_registry" ] ||
    fail "pre-release node-agent reference has no registry prefix: $pre_na_ref"
  [ "$cp_registry" = "$na_registry" ] ||
    fail "pre-release images use different registries: $cp_registry and $na_registry"
  [ "$pre_cp_pin" = "$cp_repo@$pre_cp_digest" ] ||
    fail "pre-release control-plane pinnedRef $pre_cp_pin does not bind $cp_repo@$pre_cp_digest"
  [ "$pre_na_pin" = "$na_repo@$pre_na_digest" ] ||
    fail "pre-release node-agent pinnedRef $pre_na_pin does not bind $na_repo@$pre_na_digest"

  if [ -n "$version" ] && [ "$version" != "$pre_version" ]; then
    fail "--version $version does not match the pre-release manifest ($pre_version)"
  fi
  version=$pre_version
  if [ -n "$registry" ] && [ "$registry" != "$cp_registry" ]; then
    fail "--registry $registry does not match the pre-release image registry $cp_registry"
  fi
  [ -n "$output" ] || output=./release-$version-final.json
  cli_path=$self_dir/bin/kosadm
  mkdir -p "$self_dir/bin" || fail "cannot create $self_dir/bin"
  if same_path "$output" "$finalize"; then
    fail "--output must differ from the pre-release manifest: $finalize"
  fi
  if same_path "$output" "$cli_path"; then
    fail "--output must differ from the CLI binary: $cli_path"
  fi

  [ "$control_commit" = "$pre_kosd" ] ||
    fail "kosd checkout is at $control_commit, but the pre-release manifest recorded $pre_kosd"
  [ "$node_commit" = "$pre_node" ] ||
    fail "kos-node checkout is at $node_commit, but the pre-release manifest recorded $pre_node"
  [ "$pre_def_commit" = "$pre_kosd" ] ||
    fail "pre-release definitions commit $pre_def_commit does not match kosd $pre_kosd"

  definitions_sha256=$(definitions_digest "$kosd_dir/config/crd") || exit 1
  [ "$definitions_sha256" = "$pre_def_sha" ] ||
    fail "object definition checksum $definitions_sha256 does not match the pre-release manifest ($pre_def_sha)"

  index_file=$self_dir/pkg/install/capability_index.json
  [ -f "$index_file" ] || fail "capability index not found: $index_file"
  jq -s -e --arg digest "$pre_cp_digest" '
    def digest: if type == "string" then test("^sha256:[0-9a-f]{64}$") else false end;
    def validEntry:
      if type == "object" then
        (.digest | digest) and
        (.["shared-class-delete-approvals/v1"] | type == "boolean")
      else false end;
    length == 1 and (.[0] |
      type == "array" and
      all(.[]; validEntry) and
      ([.[] | select(.digest == $digest and .["shared-class-delete-approvals/v1"] == true)] | length) > 0 and
      ([.[] | select(.digest == $digest and .["shared-class-delete-approvals/v1"] != true)] | length) == 0
    )
  ' "$index_file" >/dev/null ||
    fail "capability index $index_file must be one JSON document registering $pre_cp_digest with shared-class-delete-approvals/v1=true"

  prepare_output "$output"
  prepare_cli_stage

  echo "building final kosadm from $adm_commit" >&2
  (cd "$self_dir" && go build -trimpath -o "$cli_candidate" ./cmd/kosadm) ||
    fail "failed to build final kosadm"
  cli_sha_line=$(sha256_file "$cli_candidate") ||
    fail "failed to hash final kosadm binary"
  cli_sha=${cli_sha_line%% *}
  require_hex64 "$cli_sha" "final kosadm binary"
  pre_manifest_sha_line=$(sha256_file "$finalize") ||
    fail "failed to hash the pre-release manifest"
  pre_manifest_sha=${pre_manifest_sha_line%% *}
  require_hex64 "$pre_manifest_sha" "pre-release manifest"

  generated_at=$(date -u +%Y-%m-%dT%H:%M:%SZ) ||
    fail "failed to read the current UTC time"

  if ! cat >"$tmp_manifest" <<EOF
{
  "stage": "final",
  "version": "$version",
  "generatedAt": "$generated_at",
  "commits": {
    "kosadm": "$adm_commit",
    "kosd": "$pre_kosd",
    "kosNode": "$pre_node"
  },
  "cli": {
    "path": "bin/kosadm",
    "sha256": "$cli_sha"
  },
  "images": {
    "controlPlane": {
      "ref": "$pre_cp_ref",
      "pinnedRef": "$pre_cp_pin",
      "digest": "$pre_cp_digest"
    },
    "nodeAgent": {
      "ref": "$pre_na_ref",
      "pinnedRef": "$pre_na_pin",
      "digest": "$pre_na_digest"
    }
  },
  "definitions": {
    "commit": "$pre_def_commit",
    "path": "config/crd",
    "sha256": "$pre_def_sha"
  },
  "capabilityIndex": {
    "path": "pkg/install/capability_index.json",
    "controlPlaneDigest": "$pre_cp_digest",
    "shared-class-delete-approvals/v1": true
  },
  "preRelease": {
    "kosadm": "$pre_adm",
    "sha256": "$pre_manifest_sha"
  }
}
EOF
  then
    fail "failed to write the final release manifest to $tmp_manifest"
  fi

  begin_transaction "$cli_path" "$output" ||
    fail "failed to start the release transaction"
  if ! commit_transaction; then
    if rollback_transaction; then
      fail "failed to publish the final release manifest at $output; the previous CLI and manifest were restored"
    fi
    fail "failed to publish the final release manifest at $output; automatic rollback did not complete"
  fi

  echo "final release manifest: $output" >&2
  echo "kosadm binary: $cli_path (sha256 $cli_sha)" >&2
  echo "control-plane digest: $pre_cp_digest" >&2
  exit 0
fi

[ -n "$version" ] || { usage >&2; exit 2; }
[ -n "$registry" ] || { usage >&2; exit 2; }
[ -n "$push_registry" ] || push_registry=$registry
[ -n "$output" ] || output=./release-$version.json
case "$version" in
  *[!A-Za-z0-9._-]*) fail "invalid version tag: $version" ;;
esac

# Preflight every local failure before any push: output writability, the
# object-definition checksum and the CLI build all fail without touching a
# registry.
cli_path=$self_dir/bin/kosadm
mkdir -p "$self_dir/bin" || fail "cannot create $self_dir/bin"
if same_path "$output" "$cli_path"; then
  fail "--output must differ from the CLI binary: $cli_path"
fi
prepare_output "$output"
definitions_sha256=$(definitions_digest "$kosd_dir/config/crd") || exit 1
generated_at=$(date -u +%Y-%m-%dT%H:%M:%SZ) ||
  fail "failed to read the current UTC time"

control_ref=$registry/kos-control-plane:$version
node_ref=$registry/kos-node:$version
push_control_ref=$push_registry/kos-control-plane:$version
push_node_ref=$push_registry/kos-node:$version
control_pin=$control_ref
node_pin=$node_ref
control_pin_prefix=$registry/kos-control-plane@
node_pin_prefix=$registry/kos-node@
control_digest=
node_digest=
control_attempted=0
control_pushed=0
node_attempted=0
node_pushed=0

prepare_cli_stage
echo "building pre-release kosadm from $adm_commit" >&2
(cd "$self_dir" && go build -trimpath -o "$cli_candidate" ./cmd/kosadm) ||
  fail "failed to build pre-release kosadm"

echo "building kos-control-plane:$version from $control_commit" >&2
docker build -t "$control_ref" "$kosd_dir" >&2 ||
  fail "failed to build the control-plane image"
echo "building kos-node:$version from $node_commit" >&2
docker build --build-arg VERSION="$version" --build-arg REVISION="$node_commit" \
  -t "$node_ref" "$node_dir" >&2 ||
  fail "failed to build the node-agent image"

report_partial() {
  if [ "$push" != 1 ]; then
    echo "no images were pushed" >&2
  else
    echo "remote state after the failure:" >&2
    report_image "control-plane" "$control_attempted" "$control_pushed" \
      "$push_control_ref" "$control_digest"
    report_image "node-agent" "$node_attempted" "$node_pushed" \
      "$push_node_ref" "$node_digest"
    echo "  verify a pushed tag with: docker manifest inspect <pushed-ref>" >&2
  fi
  if [ "$rollback_failed" = 1 ]; then
    echo "the release manifest $output may not match the previous CLI; see the backup paths above" >&2
  elif [ -e "$output" ]; then
    echo "the existing manifest $output was left unchanged" >&2
  else
    echo "no manifest was written to $output" >&2
  fi
  echo "re-run the same command to retry; pushing the same image again is idempotent" >&2
}

report_image() {
  label=$1
  attempted=$2
  succeeded=$3
  ref=$4
  digest=$5
  if [ "$succeeded" = 1 ] && [ -n "$digest" ]; then
    echo "  pushed $label: $ref (manifest digest $digest)" >&2
  elif [ "$succeeded" = 1 ]; then
    echo "  pushed $label: $ref (push succeeded, but no unique digest was parsed; inspect it)" >&2
  elif [ "$attempted" = 1 ]; then
    echo "  failed $label: $ref (push did not complete; verify it before retrying)" >&2
  else
    echo "  not pushed $label: $ref" >&2
  fi
}

push_image() {
  push_target_ref=$1
  push_log_file=$2
  push_succeeded=0
  push_digest=
  if ! docker push "$push_target_ref" >"$push_log_file" 2>&1; then
    cat "$push_log_file" >&2 || true
    return 1
  fi
  push_succeeded=1
  cat "$push_log_file" >&2 || true
  push_raw_digests=$(sed -n 's/.*digest: \(sha256:[0-9a-f]\{64\}\).*/\1/p' "$push_log_file") || {
    echo "failed to read the push receipt of $push_target_ref" >&2
    return 1
  }
  push_digest_count=0
  push_digest_value=
  while IFS= read -r push_found; do
    [ -n "$push_found" ] || continue
    if [ "$push_digest_count" = 0 ]; then
      push_digest_value=$push_found
      push_digest_count=1
    elif [ "$push_found" != "$push_digest_value" ]; then
      push_digest_count=2
    fi
  done <<EOF
$push_raw_digests
EOF
  if [ "$push_digest_count" -ne 1 ]; then
    echo "cannot bind a unique manifest digest from the push of $push_target_ref (found $push_digest_count)" >&2
    return 1
  fi
  push_digest=$push_digest_value
  return 0
}

if [ "$push" = 1 ]; then
  docker tag "$control_ref" "$push_control_ref" >&2 ||
    fail "failed to tag the control-plane image for pushing"
  docker tag "$node_ref" "$push_node_ref" >&2 ||
    fail "failed to tag the node-agent image for pushing"
  control_attempted=1
  if push_image "$push_control_ref" "$tmp_dir/push-control.log"; then
    control_pushed=1
    control_digest=$push_digest
    control_pin=$control_pin_prefix$control_digest
  else
    control_pushed=$push_succeeded
    echo "control-plane image push failed: $push_control_ref" >&2
    report_partial
    exit 1
  fi

  node_attempted=1
  if push_image "$push_node_ref" "$tmp_dir/push-node.log"; then
    node_pushed=1
    node_digest=$push_digest
    node_pin=$node_pin_prefix$node_digest
  else
    node_pushed=$push_succeeded
    echo "node-agent image push failed: $push_node_ref" >&2
    report_partial
    exit 1
  fi
fi

if ! cat >"$tmp_manifest" <<EOF
{
  "stage": "pre-release",
  "version": "$version",
  "generatedAt": "$generated_at",
  "commits": {
    "kosadm": "$adm_commit",
    "kosd": "$control_commit",
    "kosNode": "$node_commit"
  },
  "images": {
    "controlPlane": {
      "ref": "$control_ref",
      "pinnedRef": "$control_pin",
      "digest": "$control_digest"
    },
    "nodeAgent": {
      "ref": "$node_ref",
      "pinnedRef": "$node_pin",
      "digest": "$node_digest"
    }
  },
  "definitions": {
    "commit": "$control_commit",
    "path": "config/crd",
    "sha256": "$definitions_sha256"
  }
}
EOF
then
  echo "failed to write the release manifest to $tmp_manifest" >&2
  report_partial
  exit 1
fi
begin_transaction "$cli_path" "$output" || {
  report_partial
  exit 1
}
if ! commit_transaction; then
  if rollback_transaction; then
    echo "the previous CLI and manifest were restored" >&2
  else
    echo "automatic rollback did not complete; see backup paths above" >&2
  fi
  report_partial
  exit 1
fi

echo "release manifest: $output" >&2
echo "kosadm binary: $self_dir/bin/kosadm" >&2
if [ -n "$control_digest" ]; then
  echo "control-plane digest: $control_digest" >&2
  echo "register it in pkg/install/capability_index.json with shared-class-delete-approvals/v1=true, commit that change, then run --finalize $output" >&2
fi
