# Resources slipway no longer uses: each team's release keeps its users, tokens and spend in its own PostgreSQL, encrypted with a
# key from a Kubernetes Secret. Terraform forgets the ones that hold data and leaves them in AWS. Delete them by hand when
# nothing needs them.

removed {
  from = aws_dynamodb_table.finops

  lifecycle { destroy = false }
}

removed {
  from = aws_kms_key.github_tokens

  lifecycle { destroy = false }
}

removed {
  from = aws_kms_alias.github_tokens

  lifecycle { destroy = false }
}
