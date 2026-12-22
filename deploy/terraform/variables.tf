variable "policy_file" {
  description = "Path of the repair policy (YAML)."
  type        = string
}

variable "reports" {
  description = "Paths of the reports for this policy, made with: repairplan plan -o json. All must pass."
  type        = set(string)
  default     = []
}

variable "image" {
  description = "Image of the controller. Use the same version as the repairplan that made the reports."
  type        = string
}

variable "apply" {
  description = "Let the controller cordon nodes. Otherwise it only logs what it would do."
  type        = bool
  default     = false
}
