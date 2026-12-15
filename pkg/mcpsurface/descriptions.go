// The MCP surface's tool names and descriptions, in one place.
//
// This file is BEHAVIOR, not help text. A description is the sole instruction a
// model receives about when to call a tool: nothing else in the system tells it,
// and nothing else in the system will notice if the instruction stops being
// given. An edit that turns "call this before answering anything that may depend
// on earlier conversation" into a summary of what the tool does does not break a
// build, does not fail a request, and reduces the surface to whatever the model
// would have guessed on its own.
//
// So the text lives here rather than at each AddTool call, and surface_test.go
// asserts its content. Changing a description is meant to fail a test, so that it
// is a decision someone made rather than a tidy-up someone did.
package mcpsurface

import (
	"strings"

	"github.com/alphauslabs/jennah/pkg/docsurl"
)

// The published tool names. They are part of the surface a host configuration
// and a model's tool call both name, so they change on the same terms the
// descriptions do.
const (
	ToolDescribeReach = "describe_reach"

	// ToolRecall reads memory. One tool, not two: the caller never picks a
	// retrieval strategy.
	ToolRecall = "recall_memory"
	// ToolInspect reads a scope's knowledge graph as it stands, or stood.
	ToolInspect = "inspect_memory"
	// ToolWrite submits a conversation for formation.
	ToolWrite = "remember_conversation"
	// ToolOutcome reports what a submitted formation decided.
	ToolOutcome = "formation_outcome"

	ToolListDatasets    = "list_datasets"
	ToolDescribeDataset = "describe_dataset"
	ToolQueryRows       = "query_rows"

	ToolListApprovals   = "list_approvals"
	ToolGetApproval     = "get_approval"
	ToolRequestApproval = "request_approval"

	ToolListManagedAgents    = "list_managed_agents"
	ToolDescribeManagedAgent = "describe_managed_agent"
)

// docsLine closes each description with a pointer to the tool's section of the
// published MCP page. It is addressed to whoever configured the server, so a model
// reads it as reference for that person and not as one more step to take.
const docsLine = "\n\nReference for whoever configured this server: " + docsurl.Base + "mcp/"

func code(s string) string { return "`" + s + "`" }

// DescribeReachDescription makes the surface discoverable from inside it.
const DescribeReachDescription = `Report what this connection can read and write in Jennah: the memory scopes, datasets, and approvals this credential reaches, where remembering writes, who approvals are put to, and which tools are available as a result.

Call this FIRST when you need to know what you can look at, or when a read is refused and you need to know why. It reads nothing but the credential's own reach.` + docsLine + "#describe_reach"

// RecallDescription tells a model WHEN to recall, not what recall is.
//
// The second paragraph is the load-bearing one. A model given only "searches
// memory" calls this when the user asks what it remembers, which is the rarest
// case. The value is in the turns where the user does not mention memory at all
// and the answer depends on something established weeks ago.
const RecallDescription = `Recall what is remembered about this user and their world from earlier conversations.

Call this BEFORE answering anything that could depend on earlier conversation: preferences, decisions, names, projects, constraints, corrections, or anything the user refers to as if you already know it. Do not wait to be asked what you remember; by then the answer has usually already been given wrongly.

One call returns both the relevant passages and the related facts and relationships around them. There is no retrieval strategy to choose. Leave ` + "`scope`" + ` out to read this connection's own memory; name another scope only when the user asks about memory kept elsewhere.

An empty result means nothing has been remembered yet. That is the ordinary state of a new scope, not a failure, and it is worth calling again later in the same conversation once more has been said.` + docsLine + "#recall_memory"

// InspectDescription tells a model when the graph itself is the answer.
const InspectDescription = `Read the facts and relationships held in a memory scope, as they stand now or as they stood at a past time.

Call this when the question is about what is known as a whole or how it changed (what was believed on a date, what superseded what), rather than about one topic; for a topic, ` + "`" + ToolRecall + "`" + ` is the better first call. Leave ` + "`scope`" + ` out to read this connection's own memory.` + docsLine + "#inspect_memory"

// WriteDescription tells a model WHEN to write, and, just as importantly, when
// not to. A model that never calls this leaves memory empty, and one that calls
// it on every exchange buries what was durable.
const WriteDescription = `Remember a conversation: submit it so that what it established is extracted, reconciled against what is already known, and kept in this connection's memory.

Call this when the conversation established something DURABLE about the user or their world: a preference, a decision, a correction to something previously believed, a fact about their work, their people, their constraints or their plans. A correction matters most of all, because it is what stops an old answer being repeated.

Do NOT call this for transient exchange: a greeting, a one-off question answered from general knowledge, small talk, or a request whose value ends when it is served. Writing those in makes later recall worse rather than better.

Where it is remembered is fixed for this connection; you cannot choose it. You do not decide what is extracted or how it is reconciled. Submitting the same conversation twice is one memory, not two.

This returns as soon as the work is accepted, carrying a handle. It does not wait for the work to finish, and the work continues whether or not you wait.` + docsLine + "#remember_conversation"

// OutcomeDescription names the condition under which following up is worth it,
// because the honest answer is usually that it is not.
const OutcomeDescription = `Report what a submitted conversation's formation decided, given the handle ` + "`remember_conversation`" + ` returned.

Call this when the outcome actually changes what you will say or do: the user asked whether something was remembered, or you need to know whether a correction displaced what was believed before. A formation that is still running is reported as running, and one that could not complete is reported as failed, with the reason.

Do not poll this to completion. The work proceeds without you.

A handle stays answerable for 7 days after its work ends. After that it reports as unknown; nothing has been lost, and what the formation wrote is reachable through ` + "`" + ToolRecall + "`" + `.` + docsLine + "#formation_outcome"

const ListDatasetsDescription = `List the application datasets this credential can read: the structured records agents and their tools keep, such as configuration, state, and event logs.

Call this when the user asks about records, data, or an agent's activity and you don't yet know which dataset holds it. Then use ` + "`" + ToolDescribeDataset + "`" + ` to learn its tables before querying.` + docsLine + "#list_datasets"

const DescribeDatasetDescription = `Describe one dataset: its tables, each table's columns and types, primary key, retention, and any descriptions its author declared.

Call this before ` + "`" + ToolQueryRows + "`" + ` on a dataset you haven't described in this conversation, so your filters name real columns with values of the right type.` + docsLine + "#describe_dataset"

const QueryRowsDescription = `Read rows from one table of a dataset, with optional filters, ordering, and a limit. This only reads.

Each filter is ` + "`column<op>value`" + ` with op one of =, <, <=, >, >=, and filters combine with AND; there is no OR or !=. A timestamp is written as RFC 3339 (2026-11-13T00:00:00Z). Order as ` + "`column`" + ` or ` + "`column:desc`" + `. At most 100 rows come back per call; when more match, the result says so and carries a page token for the next call.

To get the newest row of a kind, filter on it, order by its time descending, and set limit 1.` + docsLine + "#query_rows"

const ListApprovalsDescription = `List the approval requests this credential can see, newest first, optionally only those in one status (pending, approved, rejected, expired, cancelled).

Call this when the user asks what is waiting on a person, or what was asked and decided recently. Use ` + "`" + ToolGetApproval + "`" + ` for who decided one and when.` + docsLine + "#list_approvals"

// GetApprovalDescription tells a model what each state permits, because this is
// also how a model learns the outcome of what it asked.
const GetApprovalDescription = `Read one approval request: its status, who it was put to and whether each was reached, and every recorded decision with who made it and when. This is Jennah's record of the decision.

Take a gated action ONLY when this reports approved. Rejected, expired, and cancelled all mean no: an approval nobody answered in time is a refusal, not silence you may act on.

This never waits for a decision. While an approval is pending, tell the user it is waiting on a person rather than calling this repeatedly.` + docsLine + "#get_approval"

// RequestApprovalDescription tells a model when to ask, and that asking is not
// permission.
const RequestApprovalDescription = `Ask a person to approve an action before you take it.

Call this BEFORE an action that needs a person's sign-off: one that spends money, changes something other people rely on, cannot be undone, or that you were told needs approval. Describe the action exactly as you intend to take it, because the approver decides on what you write here, and an action that differs from what was approved was not approved.

Who is asked, and how many must agree, is fixed for this connection. You cannot choose or change the approvers.

This returns as soon as the request is sent, carrying an approval id and a pending status. It does not wait for anyone to decide. A pending approval is not permission: do not take the action until ` + "`" + ToolGetApproval + "`" + ` reports it approved. Asking again with the same title, summary and payload returns the same request rather than asking twice.` + docsLine + "#request_approval"

const ListManagedAgentsDescription = `List the managed agents Jennah runs for this enterprise, such as the AWS Spend Guardrail, and the installations of each that this credential can read.

Call this when the user asks about one of them, or what Jennah's agents are doing.` + docsLine + "#list_managed_agents"

const DescribeManagedAgentDescription = `Explain one managed agent: what it does, which datasets it keeps and how they are named, how to read its current state, and what each of its event kinds means.

Call this before answering a question about a managed agent's state or activity, then read its datasets with ` + "`" + ToolQueryRows + "`" + `.` + docsLine + "#describe_managed_agent"

// Instructions is what the server tells a host when it connects: what the server
// is for, and when a model should use it. Hosts load MCP tools on demand, so a
// tool's description may never reach the model; the instructions are shown at
// connection whether or not any tool is loaded.
//
// It never tells the model to disregard the host's memory or instructions: a host
// trusts server instructions less than its own, and text that argues with the
// host is the shape of the prompt injection this surface is built to resist.
//
// A paragraph about remembering appears only when a memory scope is configured,
// and one about requesting approvals only when approvers are, so the model is
// never sent looking for tools the server does not publish.
func Instructions(cfg Config) string {
	var b strings.Builder
	if cfg.IncludeManagedAgents {
		b.WriteString("This server is Jennah, the system of record for this enterprise's agents: what they remember, the records they work on, the approvals people gave or refused, and the managed agents Jennah runs. ")
	} else {
		b.WriteString("This server is Jennah, the system of record for this enterprise's agents: what they remember, the records they work on, and the approvals people gave or refused. ")
	}
	b.WriteString("Call " + code(ToolDescribeReach) + " to learn what this connection can read.\n\n")
	b.WriteString("Call " + code(ToolRecall) + " before answering anything that could depend on earlier conversation, such as preferences, decisions, names, projects, or corrections, rather than only when asked what is remembered. ")
	if cfg.IncludeManagedAgents {
		b.WriteString("For questions about records or an agent's activity, find the dataset with " + code(ToolListDatasets) + " and read it with " + code(ToolQueryRows) + "; for a managed agent, start with " + code(ToolDescribeManagedAgent) + ". ")
	} else {
		b.WriteString("For questions about records or an agent's activity, find the dataset with " + code(ToolListDatasets) + " and read it with " + code(ToolQueryRows) + ". ")
	}
	b.WriteString("For what people approved or refused, use " + code(ToolListApprovals) + " and " + code(ToolGetApproval) + ".")
	if cfg.Memory != "" {
		b.WriteString("\n\nThis connection's own memory is the scope \"" + cfg.Memory + "\". Call " + code(ToolWrite) + " when a conversation establishes something durable about the user or their world, especially a correction; not for transient exchange. " +
			code(ToolOutcome) + " reports what a submitted conversation's formation decided, when that changes what you will do.")
	}
	if len(cfg.Approvers) > 0 {
		b.WriteString("\n\nSome actions need a person's sign-off: one that spends money, changes something other people rely on, cannot be undone, or that you were told needs approval. " +
			"Before taking one, ask with " + code(ToolRequestApproval) + ", and take it only once " + code(ToolGetApproval) + " reports it approved. Who is asked is fixed for this connection.")
	}
	return b.String()
}
