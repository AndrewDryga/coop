#!/bin/bash
# Claude activates this hook only while /sweep is active. Queue state is authoritative on every
# Stop attempt: the model can release itself by finishing or blocking each actionable task.
#
# Actionable means: every folder in 00_todo/ EXCEPT one that cannot start yet, and every folder in
# 10_in_progress/ EXCEPT one someone else holds.
#
# A todo task cannot start yet while the task its `waits_on:` names is unfinished, or while its
# `not_before:` time is still ahead. `coop tasks queues --waiting` lists those folders. Such a wait
# ends by itself, so a sweep has nothing to finish in the task and no reason to block it. A wait
# nothing will ever meet is not listed: that task stays actionable, for the sweep to block.
#
# Someone else holds an in-progress task through a fork's assignment, a live lease (a running
# `coop loop`), or another agent's live claim. `coop tasks queues --held` lists those folders. A
# sweep may neither finish such a task (it would overwrite that work) nor block it (it would park
# someone else's in-flight task). A dead claimant, an unbound claim, or a claim held by this very
# agent (coop finds its pid in its own ancestry) stays actionable.
#
# Without `coop` on PATH, or when it cannot print a list, the held list is empty and the hook counts
# every in-progress task. In place of the waiting list (a box has no coop, and an older coop has no
# --waiting) the hook reads one wait itself: a todo task whose task.md front matter has a
# `not_before:` RFC 3339 time that GNU `date -d` reads as still ahead. The box's tasks_claim refuses
# that task, so counting it would hold the sweep for good. Anything else counts, `waits_on:` too.

queue_paths() {
  if command -v coop >/dev/null 2>&1; then
    paths=$(cd "$CLAUDE_PROJECT_DIR" && coop tasks queues) || return 1
    printf '%s\n' "$paths"
    return
  fi
  find "$CLAUDE_PROJECT_DIR" -type d -path '*/.agent/tasks' -prune -print
}

# left_alone prints the task folders `coop tasks queues $1` lists, one per line: --held for the
# in-progress ones someone else holds, --waiting for the todo ones that cannot start yet. It fails
# when coop is unavailable or cannot tell.
left_alone() {
  command -v coop >/dev/null 2>&1 || return 1
  (cd "$CLAUDE_PROJECT_DIR" && coop tasks queues "$1" </dev/null 2>/dev/null)
}

# not_due_yet succeeds only when the task.md at $1 opens with front matter whose last `not_before:`
# line is an RFC 3339 time still ahead. co:op holds back nothing for a value it cannot read as such a
# time, so a value of another shape counts even where `date -d` would read it ("next tuesday").
not_due_yet() {
  local line value="" opened="" closed="" at now
  local rfc3339='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$'
  [ -f "$1" ] || return 1
  while IFS= read -r line || [ -n "$line" ]; do
    line=${line%$'\r'}
    if [ -z "$opened" ]; then
      [ "$line" = --- ] || return 1
      opened=1
    elif [ "$line" = --- ]; then
      closed=1
      break
    elif [[ $line == not_before:* ]]; then
      value=${line#not_before:}
    fi
  done < "$1"
  [ -n "$closed" ] || return 1
  value=${value#"${value%%[![:space:]]*}"}
  value=${value%"${value##*[![:space:]]}"}
  case $value in
    \"*\" | \'*\') value=${value:1:${#value}-2} ;;
  esac
  [[ $value =~ $rfc3339 ]] || return 1
  at=$(date -d "$value" +%s 2>/dev/null) || return 1
  now=$(date +%s) || return 1
  [ "$at" -gt "$now" ] 2>/dev/null
}

paths=$(queue_paths) || {
  echo "Sweep queue guard could not discover task queues; refusing to stop. Fix the reported error and retry." >&2
  exit 2
}
held=$(left_alone --held)
by_hand=""
waiting=$(left_alone --waiting) || { waiting="" by_hand=1; }
left=0
foreign=0
early=0
while IFS= read -r q; do
  [ -n "$q" ] || continue
  if [ -L "$q" ]; then
    echo "Sweep queue guard refuses symlinked queue root: $q" >&2
    exit 2
  fi
  if [ ! -d "$q" ]; then
    echo "Sweep queue guard cannot read configured queue root: $q" >&2
    exit 2
  fi
  for state in 00_todo 10_in_progress; do
    [ -d "$q/$state" ] || continue
    tasks=$(find "$q/$state" -mindepth 1 -maxdepth 1 -type d -print) || {
      echo "Sweep queue guard cannot count $q/$state; refusing to stop." >&2
      exit 2
    }
    while IFS= read -r task; do
      [ -n "$task" ] || continue
      if [ "$state" = 10_in_progress ]; then
        case $'\n'"$held"$'\n' in
          *$'\n'"$task"$'\n'*)
            foreign=$((foreign + 1)) # a fork, a running loop or another live agent holds it
            continue ;;
        esac
      else
        case $'\n'"$waiting"$'\n' in
          *$'\n'"$task"$'\n'*)
            early=$((early + 1)) # it waits for another task, or for its not_before time
            continue ;;
        esac
        if [ -n "$by_hand" ] && not_due_yet "$task/task.md"; then
          early=$((early + 1)) # coop could not say, and its not_before time is still ahead
          continue
        fi
      fi
      left=$((left + 1))
    done <<< "$tasks"
  done
done <<< "$paths"
if [ "${left:-0}" -gt 0 ]; then
  note=""
  [ "$foreign" -gt 0 ] && note=" ($foreign in progress that a fork, a running loop or another live agent holds were left alone.)"
  [ "$early" -gt 0 ] && note="$note ($early in todo that cannot start yet were left alone.)"
  echo "$left actionable task(s) remain in 00_todo or 10_in_progress across the repo's queues. Keep sweeping: finish or block every task before stopping.$note" >&2
  exit 2
fi
