variable "repo_url" {
  type        = string
  description = "Git repository URL or local Git directory path for sofa self-hosting."

  validation {
    condition     = length(trimspace(var.repo_url)) > 0
    error_message = "repo_url must not be empty."
  }
}

variable "base_branch" {
  type        = string
  description = "Base Git branch to branch the worker from."
  default     = "main"

  validation {
    condition     = length(trimspace(var.base_branch)) > 0
    error_message = "base_branch must not be empty."
  }
}

variable "git_token_ref" {
  type        = string
  description = "Optional managed secret name for Git HTTPS auth. Leave null so local Git paths and SSH remotes run without any GitHub credential; set it to the secret holding a GitHub API token when `enable_pr_delivery = true`, because `action.github_pr.upsert_pr` and `trap.github_pr.wait_merged` authenticate the REST API with this source's token."
  default     = null
}

variable "copilot_github_token_ref" {
  type        = string
  description = "Optional managed secret name for GitHub Copilot auth (leave null when using custom BYOK model_provider URL + API key)."
  default     = null
}

variable "copilot_proxy_ref" {
  type        = string
  description = "Optional managed env reference name for HTTP/HTTPS proxy URL injected into Copilot CLI subprocesses."
  default     = null
}

# ---------------------------------------------------------------------------
# Worker Session (Copilot) Model Provider & Model
# ---------------------------------------------------------------------------

variable "work_provider_type" {
  type        = string
  description = "Provider protocol type for the Copilot worker session (openai, anthropic, or azure)."
  default     = "openai"

  validation {
    condition     = contains(["openai", "anthropic", "azure"], var.work_provider_type)
    error_message = "work_provider_type must be \"openai\", \"anthropic\", or \"azure\"."
  }
}

variable "work_api_url" {
  type        = string
  description = "API root endpoint URL for the worker model provider (without /chat/completions or /responses)."
  default     = "https://api.openai.com/v1"

  validation {
    condition     = length(trimspace(var.work_api_url)) > 0
    error_message = "work_api_url must not be empty."
  }
}

variable "work_wire_api" {
  type        = string
  description = "Optional OpenAI/Azure wire API for worker (completions or responses; must be null for anthropic)."
  default     = null
}

variable "work_api_key" {
  type        = string
  description = "Direct API key for the worker model provider (mutually exclusive with work_api_key_ref)."
  sensitive   = true
  default     = null
}

variable "work_api_key_ref" {
  type        = string
  description = "Optional managed secret reference name for the worker model provider API key."
  default     = null
}

variable "work_model" {
  type        = string
  description = "Model identifier used by the Copilot implementation worker."
  default     = "claude-sonnet-4.5"

  validation {
    condition     = length(trimspace(var.work_model)) > 0
    error_message = "work_model must not be empty."
  }
}

variable "work_reasoning_effort" {
  type        = string
  description = "Optional reasoning effort for the worker model (low, medium, high, xhigh)."
  default     = null
}

# ---------------------------------------------------------------------------
# QC Session (Google Antigravity `agy` — ACP or GEMINI_API_KEY)
# ---------------------------------------------------------------------------

variable "agy_gemini_api_key_ref" {
  type        = string
  description = "Optional managed secret reference name for GEMINI_API_KEY (leave null to use local signed-in `agy acp` OAuth)."
  default     = null
}

variable "agy_mode" {
  type        = string
  description = "Optional `harness.agy` backend mode override (\"auto\", \"acp\", or \"key\"; leave null for automatic selection)."
  default     = null

  validation {
    condition     = var.agy_mode == null || contains(["auto", "acp", "key", "sdk"], var.agy_mode)
    error_message = "agy_mode must be null, \"auto\", \"acp\", \"key\", or \"sdk\"."
  }
}

variable "qc_model" {
  type        = string
  description = "Model identifier used by the independent read-only Antigravity (`agy`) QC auditor."
  default     = "gemini-4-carbon-medium"

  validation {
    condition     = length(trimspace(var.qc_model)) > 0
    error_message = "qc_model must not be empty."
  }
}

variable "qc_reasoning_effort" {
  type        = string
  description = "Optional reasoning effort for QC when `qc_model` does not embed a tier suffix (minimal, low, medium, high, xhigh)."
  default     = null
}

# ---------------------------------------------------------------------------
# Task & Governance Controls
# ---------------------------------------------------------------------------

variable "slice_prompt" {
  type        = string
  description = "Task prompt describing the slice or feature to implement."

  validation {
    condition     = length(trimspace(var.slice_prompt)) > 0
    error_message = "slice_prompt must not be empty."
  }
}

variable "writable_paths" {
  type        = list(string)
  description = "Workspace-relative glob patterns writable by the implementation worker."
  default     = ["internal/**", "cmd/**", "specs/**", "examples/**", "docs/**", "scripts/**", "plugins/**", "web/**", "README.md", "readme-en.md", "AGENTS.md"]

  validation {
    condition     = length(var.writable_paths) > 0
    error_message = "writable_paths must contain at least one path pattern."
  }
}

variable "plan_human_approval" {
  type        = bool
  description = "Mount `trap.human.approve_plan` between planning and implementation so a human signs off on the ordered slice plan."
  default     = false
}

variable "review_before_pr" {
  type        = bool
  description = "Mount `trap.human.review_code` after each slice's QC pass so a human reviews the code before its pull request is opened or updated."
  default     = false
}

variable "enable_pr_delivery" {
  type        = bool
  description = "Deliver each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` instead of chaining locally. When false, slices chain locally and `preserve.integration_branch` keeps the final branch."
  default     = false
}

variable "review_pr" {
  type        = bool
  description = "Mount `trap.human.review_pr` after the pull request is opened or updated and before waiting for merge. Only meaningful when `enable_pr_delivery = true`."
  default     = false
}
