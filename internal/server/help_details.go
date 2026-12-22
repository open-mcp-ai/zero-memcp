package server

// 动词帮助页：每条动词的 Detail 常量。
// 共用页面的动词（remote/fetch/push/sync/merge 等）共用一个常量。

const detail_put = `put [<tree>] [--where] [--at <RFC3339>] [--as <name>] $TEXT

Store content in a memory tree. If no target is given, the service chooses a default destination based on the stream declaration in SKILL.md;
when a tree path is specified, content is written as a new entry in that subtree.

Pass text separately from cmd through Termcp vars / args:
  cmd:  put notes/todo $TEXT
  vars: {"TEXT":"content can include spaces, newlines, and --"}

Reference mode does not copy content:
  cmd: ref notes/todo $1
  args: ["memories/2026-08-03/123456-local.md"]

Probe destination without writing:
  cmd:  put --where [<tree>]

Write one piece of a turn instead of a standalone entry:
  cmd: put notes/todo --at 2026-11-11T11:30:32.322+08:00 --as q.md $TEXT

A turn is written one piece at a time: q.md, a.md, then the reasoning slices
t/001.md, t/002.md, ... (numbered from 001). Every piece of one turn carries
the same --at, which is what puts them in one directory:

  <tree>/<date>/<slot>/<turn>/q.md  a.md  t/001.md  src.md

The tree is whatever you name as the target (or whatever your role's land says);
the service does not know or care which conversation a turn belongs to.
--at <RFC3339> names which turn this piece belongs to: the same --at always
lands in the same turn directory, and does not consume a sequence number.
--as <name> is this piece's file name inside that turn directory. It must be a
relative path inside the turn, and it requires --at.

The point is that a turn's pieces must share one directory: read on that
directory reassembles the whole turn, and recall uses it to say "same turn".
The server derives the date, the slot and the turn id from --at, so the caller
never spells the layout out - a copy of the layout would drift.

A successful write returns: ok <address> (<project>@<branch>:<path>; base <sha>)
The FIRST token after "ok " is the address to read back; the parenthetical is context,
and it says "default tree" when the service chose the destination because none was named. The address returned by put is a stable file reference. Writes enter the single-writer dirty layer and are immediately searchable; policy or commit folds them into history.`

const detail_ref = `
ref <tree> <addr>

Add a reference to an existing memory entry without copying its content.
The new entry records the address instead of the bytes, so the source can be
committed, archived or expired without duplicating it.

cmd:  ref notes/todo $1
args: ["memories/2026-08-03/123456-local.md"]

Write permission on <tree> and read permission on <addr> are both required.
`

const detail_since = `
since <project>@<branch>[/<tree>] <commit|empty>

List incremental changes in the tree since a commit.

Use this to resume after disconnecting: save the commit you last read, then use it after reconnecting to retrieve incremental changes,
without rereading the entire tree. If the SHA is unchanged, the result is empty; unchanged subtrees have zero cost.

Example: since proj/memories@main/ctx/team 3f2a1b94c0d5e6f70819a2b3c4d5e6f70819a2b3

A full 40-character SHA is required, or the literal "empty" for the first sync.
status prints the full SHA of every watched tree — take it from there rather
than from a short SHA, which will be rejected.
`

const detail_remind = `
remind [<project>[@<branch>[/<path>]]]

Without arguments, list current watches; specify a tree path to watch it.
remind only records interest plus the current head as a baseline. It does not
push anything: this service speaks MCP only. Use status to see whether a
watched tree moved, and since <tree> <sha> to fetch the actual changes.

Example:
  remind proj/memories@main/ctx/team
  remind
`

const detail_trees = `
trees <project>[@<branch>]

View the current tree directory and choose paths to scope put / remind / recall.
`

const detail_lock = `lock   <project>@<branch>
unlock <project>@<branch>

Lock or unlock a branch: all reads and writes by non-root credentials are denied; root is unaffected.

Locking means "pause for root to handle it": triage, transfer, archive, or reset.
Root must still be able to access it; a gate that blocks root would make the branch unusable.

Lock state is stored in zero-memcp/locks/ inside the repository; it is not part of Git history and is not visible to clone/push,
and persists across restarts. Locked branches are marked [locked] in the branch list.

Typical sequence for retiring a branch:
  lock   proj/notes@work             # the next non-root request gets 403
  ls     proj/notes@work             # triage: inspect its contents
  cp     proj/notes@work/x.md --to proj/notes@main/lessons/
  archive proj/notes@work            # finish: preserve content and move the ref to the archive namespace
  # or keep using it: unlock proj/notes@work
`

const detail_chmod = `chmod <project>[@<branch>]/<path> rule|content

Change a block's mode (the git entry bit):

  rule     100755, marked as a rule. This bit used to decide injection; injection is
           now decided by a role's --inject folders, so the bit is history and a hint
  content  100644, plain content, shown only when recalled

Injection goes to the folders a role names:  role put <name> <spec> r --inject <spec>
A credential that declares no role gets nothing injected.

write and put can only write content. To promote existing content to a rule, use chmod;
it preserves the content and changes only the mode. Commit to apply the change. Rule blocks are also indexed, so they can be recalled like any other content.

Example: chmod proj/notes@main/rules/01.md rule
`

const detail_remote_secret = `remote-secret list
remote-secret put --name <name> $TOKEN
remote-secret delete <name>

Root manages tokens for HTTP push. Stored in system/secrets/<name> (0600); only the name is shown, never the contents.
For GitHub, use http_user = "x-access-token"; for GitLab and others, use your account name.
Plain HTTP is allowed only on loopback addresses: tokens must not be sent over the network.

Example: remote-secret put gh -- $TOKEN
`

const detail_remote_key = `remote-key list
remote-key put --name <name> $PRIVATE_KEY
remote-key delete <name>

Only root can pass a private key through vars/args. It is stored in system/sshkeys/<name>.pem (0600) and never echoed.
Only unencrypted OpenSSH PEM private keys are accepted. Configure the remote host_key = "SHA256:..." fingerprint.

Example: remote-key put --name github-deploy $KEY
`

const detail_remote = `
remote [<project>]                    list remotes declared for a project
fetch <project> [<remote>]        fetch remote history into refs/remotes/<remote>/*
merge <project> <branch> from <remote>
                                     merge fetched remote branch into the local branch
                                     fast-forward and disjoint changes merge automatically;
                                     same-path-different-content is refused as a conflict
push <project> [<remote>] <branch>   push one branch (built-in transport; no batches)
         --snapshot                   push an orphan commit: one commit, no history
         --force                      allow rewriting the remote branch (needed when
                                      the remote already has a different head)

  A snapshot is how you get a destination repo with the current content and
  no history. Local history is untouched. Without --force the remote branch
  must be new or already point at this snapshot.
sync                                  this node's position: upstream, peers, downstreams
                                      each with its own watermark and how far behind it is
sync <project> [<remote>]             run one sync round against that remote and report
remote-key list | put | delete       root manages SSH private keys

Configure in TOML:

  [[remote]]
  project    = "proj/memories"
  name       = "github"
  url        = "git@github.com:org/memories.git"
  push       = ["main"]             # empty = push disabled
  fetch_only = false                # true = read-only remote
  ssh_key    = "github-deploy"     # name of the root SSH key for push
  host_key   = "SHA256:..."         # must be pinned; unknown SSH host keys are not trusted

For HTTP remotes (HTTPS), use a token:

  [[remote]]
  project    = "proj/memories"
  name       = "github"
  url        = "https://github.com/org/memories.git"
  push       = ["main"]
  http_user  = "x-access-token"     # GitHub convention
  http_token = "gh"                 # name stored by remote-secret, not the token itself

Four rules:
  - no automatic push: writes stay local; push must be called explicitly
  - no implicit commit: push is rejected with a count when there are uncommitted changes
  - no force push by default: +refspec is always rejected, and memory history is
    append-only. The one exception is "push --snapshot --force", which replaces a
    remote branch with a single orphan commit — and it only happens when you say so
  - conflicts are not silent: preserve both sides and report divergence; do not auto-merge/rebase

fetch / push / sync use the built-in transports and do not invoke system git:
SSH uses Go SSH, HTTP(S) uses smart HTTP, and local bare repository paths access the object store directly.
All three transports share the same negotiation, pack generation, and fast-forward checks.
Credentials exist only in the server-side key store (remote-key / remote-secret); they are not stored in TOML or forwarded.
fetch prefers protocol v2 (ls-refs + fetch), falls back to v0 when unsupported, and includes local branch tips in have negotiation.
gc uses the built-in packer to write pack + .idx v2, also without system git.

Example:
  sync proj/memories github
  push proj/memories github main
  fetch proj/memories github
`

const detail_srecall = `
srecall <query> [--scope <tree>] [--role q,a,t] [--json]

Same intent as recall, but fuses two independent routes by rank (RRF, k=60):
BM25 on exact terms, and the vector index for cross-language / paraphrased
intent. Both routes contribute; an entry hit by both scores higher.

Why a separate verb instead of replacing recall: recall's ordering is a
contract that scripts and plugins depend on, and pure vectors lose badly on
exact symbols (commit SHA, error code, a specific port). srecall is the one
to reach for when the wording is different from what was written down.

When a thought layer matches, the record of the same turn is carried along
automatically - that is the answer the reasoning belongs to.

Difference from recall in practice: recall is BM25-led (a rare exact string
that appears nowhere in the top candidates will be missed); srecall can find
an entry that shares no words with the query at all.
`

const detail_recall = `

recall <text> [--scope <tree>] [--role q,a,t] [--before <date>] [--after <date>] [--older-than <2h|3d>]

Semantic search. Returns addresses, scores, and excerpts of about 240 characters around matching lines.

Why return excerpts instead of bare addresses: "addr (score)" does not show what an entry is about,
so each entry must be read individually; after reading three or four entries, users switch to grep.
not because they do not want memory tools, but because each answer requires several extra round trips. Excerpts reduce N reads to zero.

Three axes narrow a search, and they compose:
  --scope <tree>          which tree
  --role q,a,t            which layer of a turn: q = the question, a = the answer,
                          t = the reasoning. One value or a comma list.
                          Entries that are not part of a turn (docs, notes) are
                          excluded when --role is set: they have no question or answer,
                          and calling them one would be a lie.
  --before / --after / --older-than    which stretch of time

Addresses are per piece, and a turn lives in a directory holding all its pieces
(q.md / a.md / t/001.md ...). Reading the directory gives the whole turn at once:
the question, the answer, every reasoning piece, and the provenance line.

Example: read 记忆体@main:record/2026-11-25/062/102445.583660-1-hostA

Three display rules keep excerpts from crowding out each other:
  ↳ same content xN                 the same text was written on several dates; the body is
                                    shown once and the other addresses are listed (nothing dropped)
  ↳ same turn xN                    other pieces of the same turn (question / answer / reasoning).
                                    The text differs — they are folded only because one turn takes
                                    one seat, so the next turn gets a chance
  [low score - no excerpt]          this hit scores below 80% of the top hit; the address and score
                                    are still given, read it if you need the body
  [related skipped: X(stop word)]   that query word is not a concept (stop word, or a fragment
                                    cut out of a longer word); no neighbours were looked up

--older-than 2h is the usual answer to "stop surfacing what we just talked about":
that text is already in your context, so finding it again is pure noise.
Entries with unknown timestamps are kept — hiding them would silently drop data
the server merely cannot date.

Example: recall why the port is 1729
    recall 海马体 --older-than 3d
    recall 索引 --before 2026-11-20 --scope BlackEggAI/weft@main:record
    recall 轮次 布局 --role a --after 2026-11-25 --before 2026-12-01
    recall 记忆体 --role t              only how it was reasoned, not the conclusions
`

const detail_read = `
read <addr> [<addr> ...]

Read full entries. Multiple entries can be read at once to reduce round trips.

A turn stores its pieces as separate files in one directory. The directory lives
under its tree, then the local date, then the 10-minute slot of that day:

    2026-11-25/062/102445.583660-1-hostA/
        q.md        the question
        a.md        the answer
        t/001.md    reasoning, piece 1
        t/002.md    reasoning, piece 2
        src.md      who wrote it

Reading the directory gives the whole turn. Reading one piece gives only that piece,
which is the right thing when you already know which part you want.

--around N lists the neighbouring turns instead: N before and N after the one you
name, oldest first, with the anchor marked >. Each line is one turn (address,
time, first line of the question), not its body — a window is "show me this
stretch", so reading the bodies of a dozen turns is a separate decision. The
anchor may be a piece address (what recall returns) or the turn directory.

Sliding exists because the next question after finding one memory is almost always
"and then?" or "how did we get here", and the turn id is a timestamp — you cannot
guess the neighbouring address.

An address is what recall / log / ls return, e.g.
BlackEggAI/zero@main.chat:notes/2026-11-25/062/102445.583660-1-hostA

Directories with recall: off cannot be read; if the declaration says "do not surface this," read must not return the full text,
or the declaration is meaningless.

Example: read BlackEggAI/zero@main.chat:notes/2026-11-25/062/102445.583660-1-hostA
         read <that turn>/t/001.md      just the first reasoning piece

Output shape:
  default      body first, then one provenance line: -- source=weft · endpoint=laptop · created=...
  --raw        the whole file byte-for-byte (for round trips and diffing)
               --raw / --bare need a single file: a directory has no one body to give
  --bare       body only, no provenance line and no ==== addr ==== separators

Bodies are stored bare — not one byte of provenance inside them. That is what makes
git's content addressing work: the same text written twice is the same blob, so
repeating it costs nothing. Provenance lives beside the body (src.md, one per turn
directory), which is why it can be moved to the end of the output without loss.
`

const detail_grep = `
grep [-i] [-c | -l] <pattern> --in <addr>[,<addr>...]

Search full text with a regular expression and surrounding lines.

--in is required and takes specific entries, never a tree: reading a body costs
about 1.6 ms, and a tree's size is not under the caller's control (one branch
measured 59k entries = 94 s, the whole store 26 s to timeout). There is no
--scope on grep. The addresses come from recall (or ls):

    recall <text> --scope <proj>@<branch>[:<tree>]   candidate addresses
    grep <pattern> --in A,B                 match inside just those entries

Pass the addresses exactly as recall printed them, comma-separated. Three
spellings are accepted: the address recall printed (main/notes/ports.md),
the block id (proj@branch:path), and its slash form (proj/branch/path).
A tree or a directory is not an address and is rejected.

For "which entry mentions this literal" in one call, prefer
recall <text> --has <literal>: it ranks by relevance and then checks the
literal exactly. Use grep when you need a regular expression, line context,
-c or -l, or the entries are already in hand.

Flags:
  -i, --ignore-case   case-insensitive match (default is case-sensitive, like shell grep)
  -c, --count         print only "N matching line(s) in M block(s)"
  -l, --files-only    list matching entry addresses only (one per line, ready for read)

BM25 is not good at pure symbols or proper nouns (QQ numbers, IPs, function names, variable names),
where grep is much more accurate than recall. This is the main reason models switch to bash and rg:
provide native grep and there is no need to switch tools.

**A pattern containing '|' must be quoted or passed through vars/args.** An
unquoted '|' is the output-pipe operator ('| head [N]' / '| tail [N]' / '| less'),
so the line is split before the pattern is read:

    grep 'a|b' --in A,B   -> works (quotes keep '|' inside the pattern)
    grep a|b --in A,B     -> error: '|' read as a pipe stage
    grep $RE --in A,B  vars={"RE":"a|b"}  -> works
    grep $1 --in A,B   args=["a|b"]        -> works

The pipe split happens *before* variables are substituted, so a $NAME / $1
reference is opaque to the parser. This is also why payloads go through vars:
data never becomes syntax.

Example (recall first, then grep the addresses it returned):
    recall 1729 --scope proj/memories@main:notes
    grep 1729 --in main/notes/ports.md,main/notes/decisions.md
    grep func.*Server --in main/rules/routing.md
    grep $RE --in main/rules/routing.md    vars={"RE":"职责|巡逻"}
`

const detail_log = `
log [N] [--scope <tree>]

Show dates, topics, and excerpts for the most recent N turns in reverse chronological order. Defaults to 5.

One line per **turn**, not per piece. A turn is one question, one answer and N
reasoning slices sharing a directory; listing the slices would fill "the last 10"
with a single turn. The label is the question.

Time comes from the path (the date directory and the HHMMSS in the turn id), not
from the commit. A bulk import stamps every historical slice with the same commit
time — sorting by that puts whatever was migrated last at the top of the timeline,
which is the one thing "what happened recently" must never show. Entries with no
date in their path are listed last, marked (no date): they are not old, they are
unknown.

Use this for "what have I been doing lately?" or "where did I leave off?" instead of listing directories.

For one conversation, narrow to a time range instead: a conversation is a
contiguous stretch of turns, and each turn's directory name carries its time.
The service does not record conversation ids — that bookkeeping belongs to the
caller, not to the store.

Example:
    log 20
    log 10 --scope BlackEggAI/weft@main:record
`

const detail_ls = `
ls [date] [--since <date> --until <date>] [--scope <tree>]

List memories, one line per memory, narrowed to a day or a date range and/or a subtree.
Without a date and without a range, lists the latest day that has data.

A turn is one line, not 5-25 lines: a turn stores its pieces as separate files
(q.md / a.md / t/001.md ...), and listing files turns one question into twenty rows.
The line gives the turn's directory (read it to get the whole turn) and the question.

What the line looks like:
    <turn dir> 答 思维链7
        <the question>
    其它                 <size> bytes      <- a doc or note, not part of a turn

Example: ls
    ls 2026-10-28
    ls --since 2026-11-20 --until 2026-11-25
    ls 2026-11-25 --scope BlackEggAI/weft@main:record
`

const detail_status = `
status

Index size: docs (document count) and terms (term count).

Use this to check whether the index is active and its size is reasonable. Returns no content.
`

const detail_help = `
help [<verb>] [--all]

no arguments: overview (same as an empty call)
with a verb: detailed help for that verb
--all: all details

Example: help
    help put
    help --all
`

const detail_commit = `
commit [<project>[@<branch>]] [-m <msg>]

Fold the dirty layer into a Git commit and advance the branch ref.

put only queues the write: it writes content to the directory-level dirty layer and returns; history has not advanced yet.
Folding is triggered by an explicit commit or by the background [commit] policy (count/time).

With no arguments, commit all projects; with a project/branch, commit only that branch.

Example: commit
    commit proj/memories@main
    commit proj/memories@main -m "organize port notes"
`

const detail_diff = `
diff <project>@<branch>
diff <project>@<branch> --to <project>@<branch>

(-> is accepted as a spelling of --to here too.)

Branch comparison: list path differences between the two sides.

The single-branch form lists changes relative to its parent commit; the arrow form compares two branches.

Branch comparison entry point: use diff audited --to raw to extract unreviewed content.

Example: diff proj/memories@main
    diff proj/memories@reviewed --to proj/memories@raw
`

const detail_branch = `
branch
branch <project>
branch <project> <new> [from <src>]

no arguments: list branches for all projects
with a project: list its branches
with a new branch name: fork a branch from src (defaults to the current branch)

Forking is a zero-byte operation: only a ref is written; no objects are copied.

Example: branch
    branch proj/memories
    branch proj/memories review from main
`

const detail_tag = `
tag <project> [<name> [<ref>]]
tag -d <project> <name>

Lightweight tag: assign a stable name to a commit.

Without a name, list all tags for the project.
-d deletes the tag but not its content; content is on the branch, and a tag is only a pointer.

Example: tag proj/memories
    tag proj/memories v1 main
    tag -d proj/memories v1
`

const detail_cp = `
cp <src>@<br>/<path> ... --to <dst>@<br>/[<path>]
mv <src>@<br>/<path> ... --to <dst>@<br>/[<path>]

(-> is accepted as a spelling of --to. --to is the one to prefer: it also
survives a shell, where > is a redirect.)

Copy (cp) or move (mv) entries across branches.

This transfer tool is for auditing and curation: move reviewed content from another branch into main,
without reading and rewriting it (which would lose the original file timestamp and mode).

mv = cp + delete; both steps complete within the same commit boundary.

Example: cp proj/memories@work/x.md --to proj/memories@main/lessons/
    mv proj/notes@work/x.md --to proj/notes@main/lessons/
`

const detail_ledger = `
ledger check <external_id>
ledger put <external_id> --result <ok|failed:...> [--identity I] [--channel C] [--action A] [--hash H] [--tree T]
ledger list [--identity I] [--since T] [--limit N]

Provenance ledger for write actions taken against outside systems (posting,
replying, commenting, submitting). It answers two questions that memory alone
could not: "which session did this, when, under which identity, on which
channel, with what result" and "has this external action already been done".

Entries are ordinary memory entries under a ledger/ subtree: same commit,
same permissions, same sync, same grep. Nothing is stored twice.

Order of use:
  1. ledger check <external_id>   before acting; "no record" means go ahead
  2. do the action
  3. ledger put <external_id> --result ok|failed:...   write the receipt

A failure must be recorded too (--result failed:<reason>): an unrecorded
failure makes the next retry look like it never happened.

Re-recording the same (external_id, result) is idempotent and returns the
existing record. A different result (failed then ok) is appended, keeping
history: the retry succeeding is itself an auditable fact.

Fields: external_id, at (server time - never client-reported), actor,
identity (a readable label; credentials are NEVER stored), channel, action,
result, content_hash.

Example:
  ledger check forum-post-8842
  ledger put forum-post-8842 --result ok --channel forum --action post --identity identity-a
  ledger list --identity identity-a --limit 20
`

const detail_tune = `
tune
tune set <key>=<value> [<key>=<value> ...]
tune role <name> set <key>=<value> ...
tune role <name> clear

The numeric thresholds behind recall, shown and changed at run time.

keys (defaults): top(3) pool(12) min_coverage(0.5) preview_ratio(0.8)
                 related_per_word(8) frag_ratio(0.5) frag_sample(64)
                 frag_min_docfreq(3) frag_min_life(3)

Why these are not constants: they are the numbers you can only settle by
reading real output. Tighten frag_ratio and core words get thrown out with
the sentence ("recall 轮次结构 一轮一次写入" lost every query word once);
loosen it and sliding-window debris shows up in the related line. Judging
which way to go takes a query, so the knob has to turn in the same session.

Why per role: on one server, a forum persona's corpus is short lines and the
main library is long design notes. "Two-character words sit next to each
other" is far more common in short lines, so one frag_ratio is too tight for
the first and too loose for the second. A role already means "what this call
looks at", so the thresholds ride along with it - no per-agent config file.

A role only overrides the keys it names; the rest follow the server default.
Values are validated (frag_ratio=1.5 would turn every word into a fragment
silently, so it is refused rather than applied).

Persisted in <data>/system/tune.json (server defaults) and roles.json
(per-role overrides) - not written back into the hand-commented TOML.
`

const detail_role = `
role ls
role put <name> <project>[@<branch>[:<subtree>]] <perm> [<spec> <perm> ...] [--inject <spec> ...] [--land <project>@<branch>:<tree>] [--note <text>]
role bind <name> <identity> [<identity> ...]
role unbind <name>
role rm <name>

A role is a named NARROWING profile: a set of boundaries a call may declare
when it wants to see less than its credential allows.

One invariant governs the whole mechanism: a role can only turn a permission
from yes into no, never the other way. Every entry must lie inside the token's
own ceiling (mount table + cap), so declaring a role - even one you were
tricked into declaring - cannot grant anything the credential did not already
have. That is what makes it safe to carry the role in the request (MCP "role"
field or the X-Memcp-Role header) instead of baking it into the token.

Why this exists: several sub-agents usually share one identity (one token),
and each should see only its own slice - e.g. one only record/forum, another
only record/chat. Mailing a token per sub-agent is a distribution problem;
letting a request widen its own rights is a privilege-escalation hole. Roles
are the third option: narrower per call, never wider.

A role must be bound to an identity before that identity may use it. Binding
is not a security boundary (narrowing cannot escalate) but a correctness one:
an unbound or misspelled role is refused loudly instead of silently meaning
"no extra restriction".

Anything not written in the role is denied. An empty role denies everything.

Perm letters: r = read, w = write a path you name yourself (write),
x = auto-land (put/ref/ledger - the service picks the landing spot).

--inject <spec> names the folders whose blocks are injected into this call's
system prompt (GET /identity). Injection belongs to the role, not to the
token: a credential with no role declared gets nothing injected - a
management identity runs the instance, it is not a working agent.

--land <project>@<branch>:<tree> names where this role's automatic writes go
(GET /identity reports it as "land", whoami as a "Land:" line). The service
does not pick a landing tree for anyone: the caller reads this back and uses
it. It must be covered by an entry that carries x, otherwise the role could
not write there anyway.

Example:
  role put essay "BlackEggAI/zero@main:skills/essay" rwx --inject "BlackEggAI/zero@main:skills/law"
  role bind essay laptop
  # from then on, laptop declaring role=essay gets skills/law/ injected
`

const detail_delete = `
delete <project>@<branch>/<path> [<path> ...]

Delete entries from a specified branch. Multiple entries can be deleted at once.

Deletions also enter the dirty layer; commit to remove them from history (they will be absent from the next commit).

Example: delete proj/memories@main/2026-10-28/old.md
`

const detail_archive = `
archive <project>@<branch> [--to <project>@<as>]

Archive a branch by moving its ref into refs/archived/; all content is preserved.

Archiving is not deletion: objects and history remain; only the branch is removed from the branch list,
and it no longer appears in the default refs for clone/push.

Typical use: when a task branch is complete, it should no longer be treated as an active line of development.

Example: archive proj/notes@work
    archive proj/notes@work --to proj/notes@work-2026-10
`

const detail_reset = `
reset <project>@<branch> from <project>@<src>

Reset a branch to the current position of another branch.

This overwrites history and can only be done explicitly by root; push never does this.
Reset clears the dirty layer on the destination branch: resetting discards all uncommitted state.

Example: reset proj/memories@main from proj/memories@import
`

const detail_write = `
write <project>[@<branch>]/<path> $TEXT

Write content to a specified path; you choose the filename and location.

Unlike put, which writes an "entry" (automatic timestamp filename + frontmatter),
write says "this path should contain exactly this content." It exists for rule files:
SKILL.md frontmatter controls injection and indexing, which cannot be expressed with put's automatic naming.

Root only: anyone who can edit SKILL.md can change who sees what, which is more dangerous than changing content itself.

Content ALWAYS travels through vars/args as a variable reference - never inline
(the protocol refuses an inline body outright, because a body must never be read
back as syntax):
  cmd:  write proj/notes@main/SKILL.md $BODY
  vars: {"BODY": "---\nname: me\n---\n"}

A redundant '--' before the reference is tolerated: write p@b/x.md -- $BODY
means the same thing. What is refused is an inline body.

Example: write proj/notes@main/rules/01.md $TEXT
`

const detail_acl = `
acl list
acl put <user> <project>[@<branch>] <perm> [--note <text>]
acl put <user> * --admin [--note <text>]
acl rm <user> <project>[@<branch>]
acl rm <user> *

Grant or revoke branch-level permissions on the server side (admin only).

This is the answer to "changing one permission should not require re-signing a
credential". The rule lives in <data>/system/acl.json and takes effect on the
next request: no reload, no restart, nothing to copy into any client.

Branch-level rules take precedence over the wildcard, so "whole project read-only
plus this one branch writable" is two rules and needs no ordering tricks.

  acl put zero-dev BlackEggAI/zero@main.shared rwx
      zero-dev may now read/write that branch even though its credential never
      listed it. That is the whole point: the credential says who you are, this
      table says what you may touch today.

  acl put weft * --admin
      lets that identity run administration verbs (config/reload/users/acl)
      without handing it an unrestricted credential.

  acl rm zero-dev BlackEggAI/zero@main.shared
      revoke. Effective immediately.
`

const detail_config = `
config show
config path
config put <TOML>
config index [--include A,B | --exclude A,B | --reset]

View or update the service config file (root only).

config show displays the currently loaded effective config.
config put atomically overwrites the config file and triggers a reload (large TOML values can be passed through vars).

config index changes ONLY [index] include/exclude, line by line, and applies
immediately - no file editing, no restart. It is the safe way to scope what
gets indexed (whitelist OR blacklist, never both):

  config index                                  show the current scope
  config index --exclude "p@main.chat,p@inbox"  stop indexing those branches
  config index --include "p@ops"                index only those branches
  config index --reset                          go back to indexing everything

Branches excluded from indexing are still readable (read / ls / log / grep all
work - they read the repository, not the index). What changes is that recall
cannot see them; scoping recall explicitly to such a branch returns an error
instead of "no matches", because "no matches" would be read as "not in memory".

Example: config show
`

const detail_reload = `
reload

Rescan all projects and rebuild the inverted index (root only).
With [index] async, the rebuild runs in the background and status reports
progress (done/total); the service keeps serving while it runs.

After directly modifying a bare repository (for example, running git commit manually or pushing with an external tool),
use this verb to force a refresh of in-memory state without restarting the process.
`

const detail_whoami = `
whoami

Show the caller's identity, capabilities, and mount scope.

For introspection and debugging: check this when investigating "why can't I write?"

Output has three lines:
  User       credential subject (the sub when the token was signed)
  Privilege  root or regular user
  Groups     groups (shown only for non-root)

This describes "who I am," not "what I can do":
read/write access to a specific project and branch depends on the intersection of the mount table and TOML config,
check status / projects for that, not whoami.
`

const detail_users = `
users

List users declared in the config and an access-control summary (root only).
`

const detail_erase = `
erase <project>@<branch>/<path>

World-tree rewrite: erase the underlying blob from EVERY commit and tree
in the branch's history, rewrite affected commits, and remove the loose
object from disk. Requires the x capability (history rewrite).

Unlike delete (which only hides the path from future commits), erase removes
the content itself so git log cannot resurrect it. Note: we only promise
complete erasure within your own repositories; external hosts (GitHub)
cannot un-remember pushed history.

Example: erase proj/me@zero/2026-11-19/leaked.md
`

const detail_replace = `
replace <project>@<branch>/<path> $TEXT

World-tree rewrite with replacement: replace the underlying blob across
every commit in the branch's history with a safe placeholder text, keeping
path timelines intact while removing the original blob.

Example: replace proj/me@zero/2026-11-19/leaked.md $TEXT   (vars: {TEXT: "[redacted]"})
`

const detail_rule = `rule [<project>[@<branch>]]

Print the full text of rule blocks (tree entries with mode 100755).

Rules are the blocks a client is meant to inject into its system prompt:
identity, principles, hard constraints. Content (100644) is never printed
here, even if it mentions rules.

  rule                      every rule this credential can read
  rule BlackEggAI/weft      one project (all its branches)
  rule BlackEggAI/weft@main one branch

Server side is deliberately dumb: it returns the text, the client decides
when to inject it and how much. That split keeps "remember who I am" out of
the storage layer.

No rules prints "no rules" and returns 404; fall back with ||.

Example: rule BlackEggAI/weft
`
