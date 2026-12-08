# Add an Issue Clone command

`jiro issue clone SOURCE` creates an Issue Clone through Jira Data Center/Server
REST API v2. The command keeps the source Project, Issue Type, and Parent. It
copies the source Description, Priority, Assignee, Labels, Components, Fix
Versions, and Custom Fields that are available on the target Create screen.
The Summary defaults to `CLONE - <source summary>` and explicit flags replace
copied values. Explicit `--field` values override copied Custom Fields.

Custom Fields absent from the target Create screen are skipped when their source
value is non-empty and are reported through a structured warning. Sprint is
excluded from generic Custom Field replay. A single valid active Sprint
Membership is added after creation; zero active memberships are ignored and
multiple active memberships fail before creation. Comments, Attachments,
Subtasks, historical Sprint Memberships, and unrelated Issue Links are not
copied.

By default the new Issue is linked outward to the source Issue with the
`Cloners` Link Type, so the clone `clones` the source and the source
`is cloned by` the clone, matching Jira's built-in clone. `--no-link` disables that step.
The command follows the existing `partial_failure` contract when a post-create
link or Sprint write fails: the new Issue is preserved, the complete stage
result is rendered, and the process exits with code 7.

## Considered options

- Cross-Project and cross-Issue-Type cloning was rejected. Native Jira cloning
  retains both; moving a clone to another Project is a separate operation.
- Replaying every source field was rejected. Custom Field GET and POST values
  are not generally interchangeable, and read-only fields must not be sent to
  Create Issue. Create-screen metadata is the copy boundary.
- Raw Sprint Custom Field replay was rejected. Sprint Memberships are normalized
  and written through the Agile API, consistent with other jiro mutations.
- A public REST clone endpoint was not assumed. The implementation therefore
  treats Create Issue, clone-link, and Sprint assignment as separate operations;
  only the first can create the Issue atomically.

## Custom Field warning boundary

Clone warning semantics apply to every source Custom Field visible to the
authenticated Principal through the Field Metadata Snapshot. The target Create
screen remains the write boundary: a visible non-empty field that is absent from
that screen or lacks the `set` operation is skipped and reported through
`issue_clone_custom_field_skipped`. Fields not visible to the Principal are
outside the warning guarantee because jiro cannot observe their source values.

## Preflight policy

The default `Cloners` preflight retains the existing requirement for the Link
Type name `Cloners`, a valid numeric ID, outward `clones`, and inward `is cloned
by`. This issue does not change the inward relationship policy.

The clone contract supports one Sprint Custom Field with the GreenHopper Sprint
schema. If Jira exposes multiple such fields, the command fails preflight rather
than guessing which field is authoritative or merging their values; field
deduplication is outside this contract.
