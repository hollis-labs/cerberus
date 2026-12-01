import { Button, Input, Pill } from "@hollis-labs/design-components"
import { useIdentity } from "@hollis-labs/kit-identity/client"
import { useEffect, useState } from "react"
import { cerberus } from "../api/cerberus"
import { ApiError } from "../api/request"
import type { ApprovalInfo } from "../api/types"
import { Loadable, messageOf, Page, Section, useLoad } from "./common"

/**
 * Who may decide here: authority is the cerberus.approve grant, whoever holds it. The console
 * shows the controls to a signed-in user whose effective scopes cover it; the server enforces the
 * grant on every decide either way.
 */
export type Approver =
  | { state: "checking" }
  | { state: "can-decide" }
  | { state: "cannot-decide"; reason: string }

const APPROVE = "cerberus.approve"

/** True when scopes grant cerberus.approve: exactly, through `*`, or through `cerberus.*`. */
export function coversApprove(scopes: readonly string[]): boolean {
  return scopes.some((s) => s === APPROVE || s === "*" || s === "cerberus.*")
}

export function useApprover(): Approver {
  const { client } = useIdentity()
  const [a, setA] = useState<Approver>({ state: "checking" })
  useEffect(() => {
    let current = true
    client
      .readProfile()
      .then((p) => {
        if (!current) return
        if (!p) {
          setA({ state: "cannot-decide", reason: "You are signed out." })
        } else if (coversApprove(p.scopes)) {
          setA({ state: "can-decide" })
        } else {
          setA({ state: "cannot-decide", reason: `Your account does not hold ${APPROVE}.` })
        }
      })
      .catch((e: unknown) => {
        if (!current) return
        const code = (e as { code?: string }).code
        setA({
          state: "cannot-decide",
          reason:
            code === "user_required"
              ? `This session has no user profile to read its scopes from. A key holding ${APPROVE} can decide approvals through the API, CLI or MCP.`
              : messageOf(e),
        })
      })
    return () => {
      current = false
    }
  }, [client])
  return a
}

function statusTone(s: ApprovalInfo["status"]) {
  switch (s) {
    case "pending":
      return "warning" as const
    case "approved":
    case "consumed":
      return "success" as const
    case "denied":
    case "revoked":
      return "danger" as const
  }
  return undefined
}

/** The text approving must type: the target's resource, else its first field, else the operation. */
export function approvalTarget(a: ApprovalInfo): string {
  if (a.target.resource) return a.target.resource
  const fields = a.target.fields ?? {}
  const keys = Object.keys(fields).sort()
  if (keys.length > 0) return fields[keys[0]]
  return `${a.connector}.${a.operation}`
}

/** One approval with its decide and revoke controls, shown only to a holder of the grant. */
export function ApprovalDetail({
  a,
  approver,
  onChanged,
}: {
  a: ApprovalInfo
  approver: Approver
  onChanged: () => void
}) {
  // Typing the target is a confirmation for the person at the keyboard, not an authority check.
  const [typed, setTyped] = useState("")
  const [reason, setReason] = useState("")
  const [result, setResult] = useState("")
  const act = (p: Promise<unknown>, done: string) => {
    setResult("")
    p.then(() => {
      setResult(done)
      onChanged()
    }).catch((e: unknown) =>
      setResult(
        e instanceof ApiError && e.status === 403
          ? `Refused (403${e.code ? ` ${e.code}` : ""}): ${e.message}`
          : messageOf(e),
      ),
    )
  }
  const target = approvalTarget(a)
  return (
    <section className="panel stack" aria-label={`Approval ${a.id}`}>
      <div>
        <Pill tone={statusTone(a.status)}>{a.status}</Pill>{" "}
        {a.progress ? <span className="text-fg-muted">({a.progress}) </span> : null}
        <span className="mono">
          {a.connector}.{a.operation}
        </span>{" "}
        on <span className="mono">{target}</span>
      </div>
      <div className="text-fg-muted">
        Asked by {a.principal.kind ?? "unknown"} via {a.principal.via ?? "unknown"}, expires{" "}
        {a.expires_at}
        {a.plan_hash ? (
          <>
            , plan <span className="mono">{a.plan_hash.slice(0, 12)}</span>
          </>
        ) : null}
      </div>
      {approver.state === "can-decide" ? (
        <>
          {a.status === "pending" ? (
            <div className="stack">
              <Input
                aria-label="Type the target to approve"
                placeholder={target}
                value={typed}
                onChange={(e) => setTyped(e.target.value)}
              />
              <Input
                aria-label="Reason"
                placeholder="why (recorded)"
                value={reason}
                onChange={(e) => setReason(e.target.value)}
              />
              <div className="flex gap-2">
                <Button
                  disabled={typed !== target}
                  onClick={() =>
                    act(cerberus.decideApproval(a.id, { approve: true, reason }), "Approved.")
                  }
                >
                  Approve
                </Button>
                <Button
                  variant="outline"
                  onClick={() =>
                    act(cerberus.decideApproval(a.id, { approve: false, reason }), "Denied.")
                  }
                >
                  Deny
                </Button>
              </div>
            </div>
          ) : null}
          {a.status === "approved" ? (
            <Button
              variant="destructive"
              onClick={() => act(cerberus.revokeApproval(a.id, reason), "Revoked.")}
            >
              Revoke
            </Button>
          ) : null}
        </>
      ) : approver.state === "cannot-decide" ? (
        <p role="note" className="text-fg-muted">
          Deciding is hidden: {approver.reason}
        </p>
      ) : null}
      {result ? <p role="status">{result}</p> : null}
    </section>
  )
}

/** The approvals list, the linked approval first (an approval link is /approvals?id=<id>). */
export function ApprovalsView({ approver }: { approver: Approver }) {
  const focus = new URLSearchParams(window.location.search).get("id") ?? ""
  const list = useLoad(() => cerberus.listApprovals(), 5_000)
  return (
    <Section title="Approvals">
      <Loadable load={list} what="approvals">
        {(r) => {
          const items = [...(r.approvals ?? [])].sort((x, y) =>
            x.id === focus ? -1 : y.id === focus ? 1 : 0,
          )
          return items.length === 0 ? (
            <p className="text-fg-muted">No approvals.</p>
          ) : (
            items.map((a) => (
              <ApprovalDetail key={a.id} a={a} approver={approver} onChanged={list.reload} />
            ))
          )
        }}
      </Loadable>
    </Section>
  )
}

export function ApprovalsPage() {
  const approver = useApprover()
  return (
    <Page>
      <ApprovalsView approver={approver} />
    </Page>
  )
}
