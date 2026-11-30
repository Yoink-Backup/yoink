# The configuration the test plans and applies: one resource of OpenTofu's built-in provider, which needs no download,
# replaced whenever its name changes, in the state of an HTTP backend (TF_HTTP_ADDRESS and its credentials).
terraform {
  backend "http" {}
}

variable "name" {
  type = string
}

resource "terraform_data" "record" {
  input            = var.name
  triggers_replace = [var.name]
}

output "name" {
  value = terraform_data.record.output
}
