#!/usr/bin/env bash
# set-secrets.sh [--fix | --update] [--yes-generate] <hostname> [service...]
#
# Audit, fill or replace the Proton Pass items a host's secret templates use.
#
#   ./scripts/set-secrets.sh music              # AUDIT (default): read-only report
#   ./scripts/set-secrets.sh --fix music        # create missing items, fill missing/empty fields
#   ./scripts/set-secrets.sh --update music navidrome   # re-enter every field of that item
#   ./scripts/set-secrets.sh common             # the shared items every host gets (admin-ssh)
#
# Item and field names come from secrets/<host>/<service>.env.tmpl, so they
# always match what deploy-lxc.sh reads.
#
# AUDIT (default, changes nothing; the read-only deploy token is enough) reports:
#   - item missing, or several items with the same title (deploys pick one at random)
#   - fields missing or empty (each checked with `pass-cli inject`, like a deploy)
#   - placeholder values still in place ("none")
#   - best effort, from `item view --output json` (shape undocumented): fields
#     stored as visible text instead of hidden, and stale fields the template
#     no longer uses. Reported as "not checked" if the JSON can't be read.
# Exit status: 0 = everything OK, 1 = issues found.
#
# --fix     prompt only for what the audit found missing or empty. Keep the rest.
# --update  prompt for every field (Enter keeps the current value). Use when a
#           field has the right name but wrong content, or to re-store everything
#           cleanly as hidden fields.
# Both write modes re-create the item: new item first, then the old one is
# permanently deleted after you confirm. Stale fields are dropped.
#
# Leak-free by design:
#   - values are typed at hidden prompts (twice) or generated, never echoed
#   - they reach pass-cli as JSON on stdin (`item create --from-template -`),
#     never as command-line arguments (`ps` shows those to every user and
#     endpoint monitoring logs them). `item update --field NAME=VALUE` only takes
#     values as arguments, which is why writes re-create the item instead.
#   - the pass-cli session lives in /dev/shm and is logged out and deleted on exit
#
# Write modes need a token with the EDITOR role on the vault. Linux only
# (/dev/shm). No root or Proxmox needed. See docs/deploy.md.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() {
  echo "usage: $0 [--fix | --update] <hostname|common> [service...]" >&2
  exit 2
}

MODE=audit
PLACEHOLDERS=(none)

# --- template parsing ------------------------------------------------------
# template_for <host> <service>: path of the template that host uses for that
# service (its own, or the shared one in secrets/common/). Empty if none.
template_for() {
  host_templates "$1" | grep -m1 "/$2\.env\.tmpl$" || true
}

# For one .env.tmpl: TPL_VAULT, TPL_ITEM, TPL_FIELDS (in file order).
TPL_VAULT="" TPL_ITEM=""
TPL_FIELDS=()
parse_template() {
  local tmpl=$1 line re='^[A-Za-z_][A-Za-z0-9_]*=\{\{ pass://([^/]+)/([^/]+)/([^/ ]+) \}\}$'
  TPL_VAULT="" TPL_ITEM="" TPL_FIELDS=()
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
    [[ $line =~ $re ]] || die "$tmpl: line is not KEY={{ pass://vault/item/field }}: ${line%%=*}"
    if [[ -z $TPL_ITEM ]]; then
      TPL_VAULT=${BASH_REMATCH[1]} TPL_ITEM=${BASH_REMATCH[2]}
    elif [[ ${BASH_REMATCH[1]} != "$TPL_VAULT" || ${BASH_REMATCH[2]} != "$TPL_ITEM" ]]; then
      die "$tmpl: all references in one template must use the same vault and item"
    fi
    TPL_FIELDS+=("${BASH_REMATCH[3]}")
  done <"$tmpl"
  [[ ${#TPL_FIELDS[@]} -gt 0 ]] || die "$tmpl: no references"
}

# --- pass-cli helpers ------------------------------------------------------
# item_ids <vault> <title>: IDs of active items with exactly this title.
item_ids() {
  local json
  json=$(pass-cli item list --vault-name "$1" --filter-state active --output json) \
    || die "pass-cli item list failed for vault '$1' (does it exist, and does the token have access?)"
  jq -e 'has("items")' >/dev/null <<<"$json" || die "unexpected 'item list' JSON (no .items)"
  jq -r --arg t "$2" '.items[] | select(.title == $t) | .id' <<<"$json"
}

# share_id_for <vault> <item id>: share ID needed by `item delete`.
# Which JSON key holds it isn't documented, so try the likely ones.
share_id_for() {
  local id
  id=$(pass-cli item list --vault-name "$1" --output json 2>/dev/null \
    | jq -r --arg id "$2" 'first(.items[] | select(.id == $id) | (.share_id // .shareId // empty))' 2>/dev/null) || true
  if [[ -z $id ]]; then
    id=$(pass-cli vault list --output json 2>/dev/null \
      | jq -r --arg v "$1" 'first(.. | objects | select((.name? // .title?) == $v)
          | (.share_id? // .shareId? // empty))' 2>/dev/null) || true
  fi
  printf '%s' "$id"
}

# read_field <vault> <item> <field>: print the value via `pass-cli inject`
# (exactly how a deploy resolves it). Empty output = missing or empty.
read_field() {
  local tmpl="$RENDER_DIR/one.tmpl" out="$RENDER_DIR/one.out" line
  printf 'V={{ pass://%s/%s/%s }}\n' "$1" "$2" "$3" >"$tmpl"
  rm -f -- "$out"
  if pass-cli inject --in-file "$tmpl" --out-file "$out" --force --file-mode 0600 >/dev/null 2>&1 \
    && [[ -s $out ]] && ! grep -qE '\{\{|pass://' "$out"; then
    IFS= read -r line <"$out" || true
    printf '%s' "${line#V=}"
  fi
  rm -f -- "$tmpl" "$out"
}

# item_field_meta <vault> <item>: best effort "<field>\t<kind>" lines from
# `item view --output json`. The JSON shape is undocumented, so this looks for
# any array of objects that have a title/name plus a kind/type.
item_field_meta() {
  pass-cli item view --vault-name "$1" --item-title "$2" --output json 2>/dev/null \
    | jq -r '[.. | arrays | .[]? | objects
              | select((has("title") or has("name")) and (has("kind") or has("type")))
              | "\(.title // .name)\t\(.kind // .type | tostring | ascii_downcase)"]
             | unique | .[]' 2>/dev/null || true
}

# --- audit -----------------------------------------------------------------
# audit_service <host> <service>: fills the A_* globals and prints a report.
A_STATE=""        # ok | missing | duplicate | issues
A_OLD_ID=""
A_NEED=()         # fields that are missing or empty
declare -A CURRENT=()
audit_service() {
  local host=$1 svc=$2 tmpl
  tmpl=$(template_for "$1" "$2")
  local -a ids issues=() notes=()
  local f v kind meta stale p
  parse_template "$tmpl"
  local ref="$TPL_VAULT/$TPL_ITEM"
  A_STATE=ok A_OLD_ID="" A_NEED=() CURRENT=()

  mapfile -t ids < <(item_ids "$TPL_VAULT" "$TPL_ITEM")
  if [[ ${#ids[@]} -eq 0 ]]; then
    A_STATE=missing A_NEED=("${TPL_FIELDS[@]}")
    printf '  %-28s MISSING   item does not exist (fields: %s)\n' "$ref" "${TPL_FIELDS[*]}"
    return
  fi
  if [[ ${#ids[@]} -gt 1 ]]; then
    A_STATE=duplicate
    printf '  %-28s DUPLICATE %d items share this title. Deploys pick one at random.\n' "$ref" "${#ids[@]}"
    printf '  %-28s           Delete the extras in Proton Pass (IDs: %s), then re-run.\n' "" "${ids[*]}"
    return
  fi
  A_OLD_ID=${ids[0]}

  for f in "${TPL_FIELDS[@]}"; do
    v=$(read_field "$TPL_VAULT" "$TPL_ITEM" "$f")
    if [[ -z $v ]]; then
      A_NEED+=("$f"); issues+=("$f: missing or empty")
      continue
    fi
    CURRENT[$f]=$v
    for p in "${PLACEHOLDERS[@]}"; do
      [[ $v == "$p" ]] && notes+=("$f: placeholder '$p' (fine for a first deploy; set the real value later)")
    done
  done

  meta=$(item_field_meta "$TPL_VAULT" "$TPL_ITEM")
  if [[ -z $meta ]]; then
    notes+=("field types / stale fields: not checked (item view JSON not understood)")
  else
    for f in "${TPL_FIELDS[@]}"; do
      kind=$(awk -F'\t' -v f="$f" '$1 == f { print $2; exit }' <<<"$meta")
      [[ -z $kind || $kind == hidden ]] || issues+=("$f: stored as '$kind', not hidden (value visible in the app). Re-store with --update")
    done
    stale=$(awk -F'\t' '{ print $1 }' <<<"$meta" | grep -vxF -f <(printf '%s\n' "${TPL_FIELDS[@]}") || true)
    [[ -z $stale ]] || issues+=("stale fields not in the template: $(paste -sd' ' <<<"$stale") (--update drops them)")
  fi

  if [[ ${#issues[@]} -gt 0 ]]; then
    A_STATE=issues
    printf '  %-28s ISSUES\n' "$ref"
  else
    printf '  %-28s OK        %s\n' "$ref" "${TPL_FIELDS[*]}"
  fi
  for p in "${issues[@]}"; do printf '  %-28s   - %s\n' "" "$p"; done
  for p in "${notes[@]}"; do printf '  %-28s   · %s\n' "" "$p"; done
  return 0
}

# --- prompting -------------------------------------------------------------
# prompt_value <field> <can_keep>: hidden prompt, typed twice. Sets VALUE, VALUE_KIND.
VALUE="" VALUE_KIND=""
prompt_value() {
  local field=$1 can_keep=$2 a b hint=":gen = random 32 bytes (base64)"
  [[ $can_keep == 1 ]] && hint+=", Enter = keep current"
  while true; do
    read -rsp "  $field ($hint): " a; printf '\n' >&2
    if [[ -z $a && $can_keep == 1 ]]; then
      VALUE=${CURRENT[$field]} VALUE_KIND=kept; return
    elif [[ -z $a ]]; then
      echo "  empty values are not allowed" >&2; continue
    elif [[ $a == :gen ]]; then
      VALUE=$(head -c 32 /dev/urandom | base64 -w0) VALUE_KIND=generated; return
    fi
    read -rsp "  $field (again): " b; printf '\n' >&2
    if [[ $a == "$b" ]]; then VALUE=$a VALUE_KIND=entered; return; fi
    echo "  values didn't match, try again" >&2
  done
}

confirm() {
  local ans
  read -rp "$1 [y/N] " ans
  [[ $ans =~ ^[Yy]([Ee][Ss])?$ ]]
}

# --- write -----------------------------------------------------------------
# write_service <host> <service>: after audit_service. --fix prompts for
# A_NEED only; --update prompts for every field.
write_service() {
  local host=$1 svc=$2 tmpl
  tmpl=$(template_for "$1" "$2")
  local ref="$TPL_VAULT/$TPL_ITEM" f i new_id share changed=0 can_keep
  local -a new_ids
  local -A NEW=() KIND=() ASK=()

  [[ $A_STATE != duplicate ]] || { log "$ref: skipped, fix the duplicates first"; return 0; }
  if [[ $MODE == fix ]]; then
    [[ $A_STATE != ok ]] || return 0
    [[ ${#A_NEED[@]} -gt 0 ]] || { log "$ref: nothing --fix can repair (see above; try --update)"; return 0; }
    for f in "${A_NEED[@]}"; do ASK[$f]=1; done
  else
    for f in "${TPL_FIELDS[@]}"; do ASK[$f]=1; done
  fi

  echo >&2
  log "$ref: enter values"
  for f in "${TPL_FIELDS[@]}"; do
    if [[ -n ${ASK[$f]:-} ]]; then
      can_keep=0; [[ -n ${CURRENT[$f]:-} ]] && can_keep=1
      prompt_value "$f" "$can_keep"
    else
      VALUE=${CURRENT[$f]} VALUE_KIND=kept
    fi
    NEW[$f]=$VALUE KIND[$f]=$VALUE_KIND
    [[ $VALUE_KIND == kept ]] || changed=1
  done
  # A re-store with no value changes still repairs field types / stale fields.
  if [[ $changed == 0 && $A_STATE == ok ]]; then
    log "$ref: nothing changed"
    return 0
  fi

  for f in "${TPL_FIELDS[@]}"; do printf '    %-28s %s\n' "$f" "${KIND[$f]}" >&2; done
  if [[ -n $A_OLD_ID ]]; then
    confirm "Replace $ref? The new item is created first, then the old one is PERMANENTLY deleted." \
      || { log "$ref: cancelled"; return 0; }
  else
    confirm "Create $ref?" || { log "$ref: cancelled"; return 0; }
  fi

  # Item JSON built from NUL-separated name/value pairs on stdin. printf is a
  # shell builtin, so no value appears in any process's arguments.
  {
    for f in "${TPL_FIELDS[@]}"; do printf '%s\0%s\0' "$f" "${NEW[$f]}"; done
  } | jq -Rs --arg title "$TPL_ITEM" \
      --arg note "Managed by nixos-configs: ${tmpl#"$REPO_ROOT"/}. Edit with scripts/set-secrets.sh." '
      split("\u0000") | .[:-1]
      | [range(0; length; 2) as $i | {kind: "hidden", title: .[$i], value: .[$i + 1]}]
      | {title: $title, note: $note, extra_fields: .}' \
    | pass-cli item create note --vault-name "$TPL_VAULT" --from-template - >/dev/null \
    || die "$ref: create failed (does the token have the editor role on '$TPL_VAULT'?). Nothing was changed"

  if [[ -n $A_OLD_ID ]]; then
    mapfile -t new_ids < <(item_ids "$TPL_VAULT" "$TPL_ITEM")
    new_id=""
    for i in "${new_ids[@]}"; do [[ $i == "$A_OLD_ID" ]] || new_id=$i; done
    [[ -n $new_id ]] || die "$ref: new item not found after create. Old item $A_OLD_ID left untouched"
    share=$(share_id_for "$TPL_VAULT" "$A_OLD_ID")
    if [[ -z $share ]] || ! pass-cli item delete --share-id "$share" --item-id "$A_OLD_ID" >/dev/null; then
      die "$ref: new item created, but the old one (ID $A_OLD_ID) could not be deleted.
  Two items now share this title and deploys may pick either one.
  Delete the OLDER '$TPL_ITEM' in Proton Pass now (ID $A_OLD_ID)."
    fi
  fi

  # Verify field by field through the same path deploys use.
  for f in "${TPL_FIELDS[@]}"; do
    [[ $(read_field "$TPL_VAULT" "$TPL_ITEM" "$f") == "${NEW[$f]}" ]] \
      || die "$ref: $f does not read back as written. Check the item in Proton Pass"
  done
  log "$ref: saved and verified"
}

main() {
  local host="" svc tmpl problems=0
  local -a services=()
  while [[ $# -gt 0 ]]; do
    case $1 in
      --fix) MODE=fix ;;
      --update) MODE=update ;;
      -h | --help) usage ;;
      -*) usage ;;
      *) if [[ -z $host ]]; then host=$1; else services+=("$1"); fi ;;
    esac
    shift
  done
  [[ -n $host ]] || usage
  require_cmds pass-cli jq base64 head awk
  [[ $host == common ]] || validate_host "$host"

  if [[ ${#services[@]} -eq 0 ]]; then
    while read -r tmpl; do services+=("$(basename "$tmpl" .env.tmpl)"); done < <(host_templates "$host")
    if [[ ${#services[@]} -eq 0 ]]; then
      log "$host has no stored secrets (Tailscale keys are minted at join time, see join-tailnet.sh)"
      exit 0
    fi
  fi
  for svc in "${services[@]}"; do
    [[ -n $(template_for "$host" "$svc") ]] || die "no template for '$svc' in secrets/$host/ or secrets/common/"
  done

  if [[ $MODE == audit ]]; then
    pass_login viewer
  else
    pass_login editor
  fi

  echo >&2
  log "audit of $host (${services[*]})"
  for svc in "${services[@]}"; do
    audit_service "$host" "$svc"
    [[ $A_STATE == ok ]] || problems=1
    [[ $MODE == audit ]] || write_service "$host" "$svc"
  done

  if [[ $MODE == audit ]]; then
    echo >&2
    if [[ $problems == 1 ]]; then
      log "issues found. Nothing was changed. Repair with: $0 --fix $host  (or --update to re-enter everything)"
      exit 1
    fi
    log "all items OK. Nothing was changed."
  else
    log "done. Push to running containers with: ./scripts/rotate-secrets.sh $host"
  fi
}

main "$@"
