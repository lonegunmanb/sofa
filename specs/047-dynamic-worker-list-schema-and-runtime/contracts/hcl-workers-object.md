# Contract — `workers` element object

`dynamic_worker.<name>.workers` is a list/tuple of objects. Each object is the body of a
`worker` block, plus the mandatory `name` attribute.

```hcl
workers = [
  {
    name = string                    # REQUIRED, unique, safe label
    upstream = <worker block value>  # REQUIRED (dynamic_worker); omitted is reserved for 054
    sandbox  = <sandbox block value> # optional -> module-unique sandbox
    harness  = <harness block value> # optional -> module-unique harness
    model_provider = <mp value> | null  # optional -> module-unique provider; null opts out
    model = string                   # REQUIRED, non-blank
    profile = string                 # optional, non-empty
    reasoning_effort = string        # optional, non-empty
    system_prompt = string           # REQUIRED, non-blank
    prompt = string                  # optional
    writable_paths = list(string)    # optional, workspace-relative
    human_approval = "optional" | "required" | "disabled"  # default "optional"
    checkpoint_every_rounds = number # default 1, positive
    permission = "approve_all"       # only legal value
    skill_directories = list(string) # optional
    tool_ids = list(string)          # optional
    terminate_tool_id = string       # optional
    write_mode = string              # inherited from worker schema
    session = object                 # inherited from worker schema

    artifacts = {                    # optional map name -> object
      <name> = {
        type        = "file" | "directory" | "text"   # REQUIRED
        path        = string                          # REQUIRED for file/directory
        description = string
        required    = bool
        non_empty   = bool
      }
    }

    imports = {                      # optional map name -> object
      <name> = { description = string, path = string, sources = list(string) }
    }

    qc = {                           # optional, at most one
      sandbox  = <sandbox value>     # optional -> worker sandbox
      harness  = <harness value>     # optional -> worker harness
      model_provider = <mp value> | null   # explicit null clears inheritance
      model = string
      reasoning_effort = string
      system_prompt = string
      prompt = string
      max_qc_rounds = number         # default 3
      max_gatekeeper_reworks = number# default 3
      retry = { max_attempts = number, backoff = string, ... }  # retry object shape
      gatekeepers = [                # >= 1 gatekeeper OR non-empty criteria
        {
          name = string              # REQUIRED
          command = list(string)     # REQUIRED
          working_dir = string       # default "."
          timeout = string           # default "10m"
          expect_exit_code = number  # default 0
          require_clean_worktree = bool  # default true
          description = string
        }
      ]
      criteria = map(string)         # non-empty map of criterion key -> description
    }

    fallbacks = [                    # optional ordered list
      {
        name = string                # REQUIRED, unique
        on = string                  # failure trigger
        target = <worker block value># fallback target worker
        max_reworks = number
        artifacts = list(<artifact value>)  # e.g. [artifact("summary")]
      }
    ]

    retry = {                        # optional, at most one
      max_attempts = number
      backoff = string
      ...
    }

    tool_uses = [                    # optional ordered list
      {
        name = string                # REQUIRED, unique
        tool_id = string             # REQUIRED, registered tool
        terminate = bool
        input = object
      }
    ]
  }
]
```

## Structural rules

1. Unknown keys inside the element object, `artifacts` entries, `imports` entries, `qc`,
   `qc.retry`, `fallbacks` entries, `retry`, `tool_uses` entries are rejected.
2. `artifacts` / `imports` are **maps keyed by name**; the key *is* the artifact/import name.
   A `name` key inside the value object is rejected as an unknown argument.
3. `gatekeepers`, `fallbacks` and `tool_uses` are **lists of objects with a `name` key**.
4. `qc` requires at least one Gatekeeper or a non-empty `criteria` map.
5. `tool_uses` is mutually exclusive with `tool_ids` / `terminate_tool_id`, and at most one
   terminating tool may be declared.
6. `artifact("x")` returns the declared artifact of *the same element*; `import_artifact.x`
   returns the declared import of *the same element*. Both resolve inside `system_prompt`,
   `prompt`, `qc.criteria`, `qc.prompt`, `qc.system_prompt` and any other inherited string.

## Block-level contract

```hcl
dynamic_worker "<name>" {
  parallelism = <positive int>   # optional
  workers     = [ ... ]          # REQUIRED list/tuple of objects
  depends_on  = [ ... ]          # golden meta attribute, allowed
  precondition { ... }           # golden meta nested block, allowed
}
```

Rejected at plan time with dedicated messages: `serial`, `for_each`, `iterator`, `content`,
`content_template`, nested `dynamic "worker"` blocks.

## Apply-time deferral

When the `workers` expression cannot be evaluated at plan time (`[for ...]` over an unknown
upstream result), the planner stores `workers_expr` and the run actor re-evaluates it during
apply. The list index order is preserved end-to-end.
