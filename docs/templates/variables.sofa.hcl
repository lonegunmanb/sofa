variable "repo_url" {
  type        = string
  description = "Git repository URL for sofa self-hosting."
}

variable "base_branch" {
  type        = string
  description = "Base Git branch to branch workers from."
  default     = "main"
}

variable "git_token_ref" {
  type        = string
  description = "Optional managed secret name for Git HTTPS auth (null for SSH)."
  default     = null
}

variable "proxy_url_ref" {
  type        = string
  description = "Managed secret name holding the HTTP/HTTPS proxy URL injected into harness subprocesses."
  default     = "SOFA_PROXY_URL"
}

variable "no_proxy_ref" {
  type        = string
  description = "Managed secret name holding the NO_PROXY list injected into harness subprocesses."
  default     = "SOFA_NO_PROXY"
}

variable "http_proxy_url" {
  type        = string
  description = "HTTP/HTTPS proxy URL exported inside gatekeeper shell commands."
}

variable "go_mod_cache_dir" {
  type        = string
  description = "Host/WSL GOMODCACHE directory mounted read-only at /go/pkg/mod inside Go sandboxes (e.g. /home/user/go/pkg/mod in WSL2)."
  default     = null
}

variable "work_sandbox_image" {
  type        = string
  description = "Container image (pre-warmed Go 1.27 + Node 22 + gopls + golangci-lint + rg + jq + uv) used by worker and merge sandboxes."
  default     = "localhost/sofa-dev:go1.27-node22"
}

variable "work_provider_type" {
  type    = string
  default = "openai"
}

variable "work_api_url" {
  type = string
}

variable "work_api_key" {
  type      = string
  sensitive = true
  default   = null
}

variable "work_api_key_ref" {
  type    = string
  default = null
}

variable "work_model" {
  type    = string
  default = "deepseek-v4.1-flash-1214"
}

variable "work_reasoning_effort" {
  type    = string
  default = "high"
}

variable "qc_provider_type" {
  type    = string
  default = "openai"
}

variable "qc_api_url" {
  type = string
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
  default = null
}

variable "qc_bearer_token" {
  type      = string
  sensitive = true
  default   = null
}

variable "qc_bearer_token_ref" {
  type    = string
  default = null
}

variable "qc_model" {
  type    = string
  default = "gpt-6.3-astra"
}

variable "qc_reasoning_effort" {
  type    = string
  default = "high"
}
