output "feature_commit_sha" {
  description = "Final verified Git commit SHA produced by worker.feature_impl."
  value       = worker.feature_impl.commit_sha
}

output "feature_branch" {
  description = "Managed Git branch containing the verified implementation."
  value       = worker.feature_impl.work_branch
}
