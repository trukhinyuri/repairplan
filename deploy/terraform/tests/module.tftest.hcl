# The reports come from the examples. A Go test keeps them up to date.
mock_provider "kubernetes" {}

variables {
  policy_file = "../../examples/policies/per-rack.yaml"
  reports     = ["tests/pass.json"]
  image       = "registry.example/repairplan-controller:v1"
}

run "good_policy" {
  command = plan
  variables {
    apply = true
  }
  assert {
    condition     = kubernetes_manifest.config["ConfigMap/repairplan-policy"].manifest.data["policy.yaml"] == file(var.policy_file)
    error_message = "The cluster must get the policy that was replayed."
  }
  assert {
    condition     = kubernetes_manifest.deployment.manifest.spec.template.spec.containers[0].image == var.image
    error_message = "The Deployment must use var.image."
  }
  assert {
    condition     = contains(kubernetes_manifest.deployment.manifest.spec.template.spec.containers[0].args, "-apply")
    error_message = "apply = true must reach the controller."
  }
  assert {
    condition     = kubernetes_manifest.deployment.manifest.spec.template.metadata.annotations["repairplan.trukhin.com/policy-sha256"] == filesha256(var.policy_file)
    error_message = "A new policy must restart the pods."
  }
}

run "only_logs_by_default" {
  command = plan
  variables {
    reports = []
  }
  assert {
    condition     = !contains(kubernetes_manifest.deployment.manifest.spec.template.spec.containers[0].args, "-apply")
    error_message = "The controller must not change the cluster unless asked to."
  }
}

run "apply_needs_a_report" {
  command = plan
  variables {
    apply   = true
    reports = []
  }
  expect_failures = [kubernetes_manifest.namespace]
}

run "failed_replay" {
  command = plan
  variables {
    policy_file = "../../examples/policies/one-at-a-time.yaml"
    reports     = ["tests/fail.json"]
  }
  expect_failures = [kubernetes_manifest.namespace]
}

run "report_of_another_version" {
  command = plan
  variables {
    policy_file = "../../examples/policies/one-at-a-time.yaml"
  }
  expect_failures = [kubernetes_manifest.namespace]
}
