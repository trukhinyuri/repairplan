locals {
  documents = [for text in split("\n---\n", file("${path.module}/../controller.yaml")) : yamldecode(text)]
  manifests = { for m in local.documents : "${m.kind}/${m.metadata.name}" => m }

  policy_sha256 = filesha256(var.policy_file)
  reports       = { for path in var.reports : path => jsondecode(file(path)) }

  policy     = local.manifests["ConfigMap/repairplan-policy"]
  deployment = local.manifests["Deployment/repairplan"]
  pod        = local.deployment.spec.template
  template = {
    metadata = merge(local.pod.metadata, {
      # The controller reads the policy once, at its start. A new policy changes
      # this annotation, and that starts new pods.
      annotations = merge(local.pod.metadata.annotations, { "repairplan.trukhin.com/policy-sha256" = local.policy_sha256 })
    })
    spec = merge(local.pod.spec, {
      containers = [for c in local.pod.spec.containers : merge(c, {
        image = var.image
        args  = concat(c.args, var.apply ? ["-apply"] : [])
      })]
    })
  }
}

# Everything else depends on the namespace, so nothing gets past these checks.
resource "kubernetes_manifest" "namespace" {
  manifest = local.manifests["Namespace/repairplan"]

  lifecycle {
    precondition {
      condition     = !var.apply || length(var.reports) > 0
      error_message = "The controller may change the cluster only with a policy that was replayed. Add a report to \"reports\", or set apply = false."
    }
    precondition {
      condition = alltrue([for r in local.reports : r.policy_sha256 == local.policy_sha256])
      error_message = join("\n", concat(
        ["These reports are about another version of ${var.policy_file}, or were made with -repair. Run repairplan again:"],
        [for path, r in local.reports : "  ${path}" if r.policy_sha256 != local.policy_sha256],
      ))
    }
    precondition {
      condition = alltrue([for r in local.reports : r.verdict == "pass"])
      error_message = join("\n", concat(
        ["The policy ${var.policy_file} did not pass its replay. Change the policy, or change its \"expect\" if you accept this result:"],
        [for path, r in local.reports : "  ${path}: ${r.verdict == "none" ? "the policy has no \"expect\", so nothing was checked" : join("; ", r.failures)}" if r.verdict != "pass"],
      ))
    }
  }
}

resource "kubernetes_manifest" "config" {
  for_each = merge(
    { for name, m in local.manifests : name => m if !contains(["Namespace", "Deployment"], m.kind) },
    { "ConfigMap/repairplan-policy" = merge(local.policy, { data = { "policy.yaml" = file(var.policy_file) } }) },
  )
  manifest = each.value

  field_manager {
    force_conflicts = true # the plan has shown whose change goes away
  }

  depends_on = [kubernetes_manifest.namespace]
}

resource "kubernetes_manifest" "deployment" {
  # Do not add a "wait" block. Kubernetes numbers the rollouts in an annotation,
  # and provider 3.6.0 fails when the number changes while it waits.
  manifest = merge(local.deployment, { spec = merge(local.deployment.spec, { template = local.template }) })

  # "kubectl rollout restart" adds an annotation to the pods.
  computed_fields = ["metadata.labels", "metadata.annotations", "spec.template.metadata.annotations"]

  field_manager {
    force_conflicts = true # the plan has shown whose change goes away
  }

  # New pods must find the new policy.
  depends_on = [kubernetes_manifest.config]
}
