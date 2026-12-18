---
name: linked-worktree-network-approval
description: reuse the main checkout’s network approval only for a verified Git worktree with the same policy
scope: security
sources: [internal/networkstate/authority.go, internal/forkspace/linked_worktree.go, internal/networkstate/worktree.go, internal/networkstate/worktree_test.go, internal/networkstate/admission.go, internal/networkstate/approval_forget.go, internal/box/network_approval.go, internal/box/network_worktree_test.go]
check: "go test ./internal/networkstate -run 'TestWorktreeNetworkApproval|TestWorktreeNetworkLocalDecisions|TestWorktreeNetworkModeAndCredentials|TestWorktreeNetworkServiceDefinition|TestWorktreeNetworkForgetCaseAlias'"
updated: 2026-12-17
---

# Reuse matching network approvals in registered Git worktrees

Verify both Git pointers and the main checkout’s live approval. Require the same network
mode, rules and reviewed service digests. Keep credentials local. A worktree’s own approval,
withdrawal or broken marker takes precedence. Never infer authority from a matching remote,
a directory name or a copied pointer. Keep [[forks-snapshot-parent-approvals]] unchanged.

**Why:** The Network menu asked for a second approval on two linked worktrees with exactly
the approved rules. A live lookup avoids another prompt and respects a later withdrawal.

## Changelog
- 2026-12-17 — Checked alternate path spellings during admission and withdrawal. Operator-only services cannot borrow parent digests. Mixed grants still require project approval.
- 2026-12-17 — Checked ordinary worktrees, independent clones, managed forks, status, launch,
  service startup and withdrawal in both directions.
