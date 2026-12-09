terraform {
  required_providers {
    plural = {
      source  = "pluralsh/plural"
      version = "0.2.41"
    }
  }
}

provider "plural" {
  use_cli = true
}

data "plural_cluster" "mgmt_cluster" {
  handle = "mgmt"
}

resource "plural_service_deployment" "cd-test" {
  name      = "tf-cd-test"
  namespace = "tf-cd-test"

  cluster = {
    handle = data.plural_cluster.mgmt_cluster.handle
  }

  helm = {
    url     = "https://stefanprodan.github.io/podinfo"
    chart   = "podinfo"
    version = "6.17.0"
  }

  # Terraform redacts this map in the plan.
  configuration = {
    example_key = "redaction-check"
  }
}
