<!-- dflook/terraform-github-actions {"type": "plan", "path": "infra/example", "workspace": "example-env", "plan_modifier": "", "variables": null} -->
Terraform plan in __infra/example__ in the __example-env__ workspace
<details open>
<summary>Plan: 2 to add, 1 to change, 2 to destroy.</summary>

```hcl
Terraform used the selected providers to generate the following execution
plan. Resource actions are indicated with the following symbols:
  + create
  ~ update in-place
  - destroy
-/+ destroy and then create replacement

Terraform will perform the following actions:

  # data.example_database_ip_rule.main will be read during apply
  # (depends on a resource or a module with changes pending)
 <= data "example_database_ip_rule" "main" {
      + id = (known after apply)
    }

  # module.cache["main"].example_database.this must be replaced
-/+ resource "example_database" "this" {
      ~ size = "small" -> "large" # forces replacement
    }

  # example_database.opensearch_clusters["main"] will be created
  + resource "example_database" "opensearch_clusters" {
      + engine = "opensearch"
    }

  # example_database_user.app will be updated in-place
  ~ resource "example_database_user" "app" {
      ~ roles = [
          + "read",
        ]
    }

  # example_node_pool.old will be destroyed
  - resource "example_node_pool" "old" {
      - name = "old"
    }

  # example_zone_record.lb["api"] (deposed object 1a2b3c4d) will be destroyed
  - resource "example_zone_record" "lb" {
      - target = "1.2.3.4"
    }

  # example_database_ip_rule.this is tainted, so must be replaced
-/+ resource "example_database_ip_rule" "this" {
    }

  # example_iam_policy.ops has moved to example_iam_policy.sre
    resource "example_iam_policy" "sre" {
        name = "readers"
    }

  # example_network.lan will be created
  + resource "example_network" "lan" {
      + project_id = "abc"
    }

Plan: 2 to add, 1 to change, 2 to destroy.
```
</details>
:mag: View full plan log: https://github.com/example/infra/actions/runs/1
