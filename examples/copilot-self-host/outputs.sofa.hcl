output "work_branch" {
  description = "Managed Git branch containing the integrated slices."
  value       = merge.integrate.work_branch
}

output "commit_sha" {
  description = "Final Git commit SHA produced by merge.integrate."
  value       = merge.integrate.commit_sha
}

output "slice_branches" {
  description = "Per-slice managed Git branches produced by dynamic_worker.implement_slices."
  value       = dynamic_worker.implement_slices.work_branches
}
