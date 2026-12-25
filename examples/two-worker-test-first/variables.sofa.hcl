variable "repo_url" {
  type        = string
  description = "Git URL or local path to the target repository."
}

variable "base_branch" {
  type        = string
  description = "Base Git branch to branch from."
  default     = "main"
}

variable "git_token_ref" {
  type        = string
  description = "Optional managed secret name holding a Git token."
  default     = null
}

variable "sandbox_image" {
  type        = string
  description = "Container image used by sandbox.go_dev."
  default     = "sofa-dev:latest"
}

variable "sandbox_cpus" {
  type        = string
  description = "CPU limit applied to sandbox.go_dev containers."
  default     = "2"
}

variable "sandbox_memory" {
  type        = string
  description = "Memory limit applied to sandbox.go_dev containers (e.g. 4g) to protect the host VM."
  default     = "4g"
}

variable "go_mod_cache_dir" {
  type        = string
  description = "Optional host Go module cache directory mounted read-only at /go/pkg/mod."
  default     = null
}

variable "task_prompt" {
  type        = string
  description = "Detailed specification or bug report for the Contract-First + Two-Worker Test-First pipeline."
}

variable "contract_writable_paths" {
  type        = list(string)
  description = "Writable path globs granted to worker.feature_contracts (shared types, interfaces, DTOs, and smoke test)."
  default     = ["**/*.go"]
}

variable "test_writable_paths" {
  type        = list(string)
  description = "Writable path globs granted to worker.feature_tests."
  default     = ["**/*_test.go"]
}

variable "impl_writable_paths" {
  type        = list(string)
  description = "Writable path globs granted to worker.feature_impl."
  default     = ["**/*.go"]
}

variable "work_provider_type" {
  type    = string
  default = "openai"
}

variable "work_api_url" {
  type    = string
  default = "https://api.openai.com/v1"
}

variable "work_wire_api" {
  type    = string
  default = "responses"
}

variable "work_api_key" {
  type      = string
  sensitive = true
  default   = null
}

variable "work_api_key_ref" {
  type    = string
  default = "WORK_API_KEY"
}

variable "work_model" {
  type    = string
  default = "gpt-5.4-mini"
}

variable "work_reasoning_effort" {
  type    = string
  default = "medium"
}

variable "qc_provider_type" {
  type    = string
  default = "openai"
}

variable "qc_api_url" {
  type    = string
  default = "https://api.openai.com/v1"
}

variable "qc_wire_api" {
  type    = string
  default = "responses"
}

variable "qc_api_key" {
  type      = string
  sensitive = true
  default   = null
}

variable "qc_api_key_ref" {
  type    = string
  default = "QC_API_KEY"
}

variable "qc_model" {
  type    = string
  default = "gpt-5.4"
}

variable "qc_reasoning_effort" {
  type    = string
  default = "high"
}
