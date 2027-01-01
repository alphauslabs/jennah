# agentgateway on AWS (ECS on Fargate)

Terraform that runs [`agentgateway`](https://agentgateway.dev/) v1.9.0 in your AWS
account, connected to Jennah, so that your agents' model and MCP requests are
checked by your enterprise's policies, approvals, and budgets. Prompts, replies,
and your provider keys stay in your account. See
[Agent gateway](../../../docs/docs/gateway.md) for what Jennah receives.

It creates:

- An ECS cluster and a Fargate service with two to ten tasks (by default), spread
  over your subnets' availability zones.
- An internal Application Load Balancer, reachable only from the networks you
  list in `client_cidrs`. It is never reachable from the internet.
- Security groups: clients to the load balancer, the load balancer to the tasks,
  and the tasks out to HTTPS only.
- An execution role that can read only the secrets you name and write the
  gateway's logs, and a task role with no permissions.
- A CloudWatch log group.
- Application Auto Scaling for the service: 2 to 10 tasks by default, scaling
  on requests per task (or CPU).

## Before you start

1. **A gateway token.** In the Jennah console, open **Agent gateway**, then
   **Remote gateways**, and create one for this deployment, or run
   `jnh gateway tokens create aws-prod`. On Jennah Cloud this needs a Pro, Scale,
   Team, or Enterprise plan.
2. **Secrets in Secrets Manager**, in the same region: the gateway token, and a
   key for each model provider in your config. Create them yourself, so their
   values never pass through Terraform:

   ```sh
   aws secretsmanager create-secret --name agentgateway/jennah-gateway-token --secret-string file://token.txt
   aws secretsmanager create-secret --name agentgateway/openai-api-key --secret-string file://openai.txt
   ```

3. **A VPC with subnets in at least two availability zones.** The tasks need
   outbound HTTPS to Jennah (`jennah-gw.alphaus.cloud:443`), to your model
   providers, to Secrets Manager, and to `cr.agentgateway.dev` for the image.
   In private subnets that means a NAT gateway (or VPC endpoints plus a mirror of
   the image). In public subnets, set `assign_public_ip = true`.
4. **Permissions for Terraform** to manage ECS, Elastic Load Balancing, EC2
   security groups, IAM roles and role policies, CloudWatch Logs, and Application
   Auto Scaling. The first time an account uses Application Auto Scaling for ECS,
   it also needs `iam:CreateServiceLinkedRole` for its service-linked role.

## Use

```hcl
module "agentgateway" {
  source = "github.com/alphauslabs/jennah//deploy/agentgateway/aws-ecs?ref=v0.33.0"

  vpc_id       = "vpc-0123456789abcdef0"
  subnet_ids   = ["subnet-aaa", "subnet-bbb"]
  client_cidrs = ["10.0.0.0/16"]

  secrets = {
    JENNAH_GATEWAY_TOKEN = "arn:aws:secretsmanager:us-east-1:111122223333:secret:agentgateway/jennah-gateway-token-AbCdEf"
    OPENAI_API_KEY       = "arn:aws:secretsmanager:us-east-1:111122223333:secret:agentgateway/openai-api-key-GhIjKl"
  }
}

output "gateway_url" {
  value = module.agentgateway.url
}
```

Then point your agents at `gateway_url` with each caller's own Jennah API key in
place of the provider key, for example `OPENAI_BASE_URL=<gateway_url>/v1`. See
[Pointing agents at the gateway](../../../docs/docs/gateway.md#pointing-agents-at-the-gateway).

### The config

By default the gateway runs [`../agentgateway.yaml`](../agentgateway.yaml), the
config the Jennah console gives you: OpenAI chat completions, checked by Jennah,
failing closed. To add routes (Amazon Bedrock, Gemini, Anthropic, Vertex AI, MCP
servers), copy that file, add them as
[Agent gateway](../../../docs/docs/gateway.md) describes, and pass it in:

```hcl
  config = file("${path.root}/agentgateway.yaml")
```

Give every route the same `extAuthz` block, keep `failureMode: deny`, and keep
`requestTimeout` on it. Every `$NAME` the config uses must be a key in `secrets`,
or the gateway does not start.

### Amazon Bedrock routes

The module creates the `<name>-task` IAM role with no permissions by default.
When routing to Amazon Bedrock, attach a least-privilege policy to `<name>-task`
granting `bedrock:InvokeModel`, `bedrock:InvokeModelWithResponseStream`, and
`bedrock:CountTokens` — do **not** grant `aws-marketplace:Subscribe` to the task
role.

Before sending traffic to a new third-party Bedrock model (such as Anthropic
Claude) for the first time in an AWS account:

1. **Subscribe once** using an admin principal with
   `aws-marketplace:ViewSubscriptions` and `aws-marketplace:Subscribe`
   (`aws bedrock list-foundation-model-agreement-offers` +
   `create-foundation-model-agreement`, then check `agreementAvailability.status`
   is `AVAILABLE` with `get-foundation-model-availability`). If the task role
   hits the `403` Marketplace error first, wait ~5 minutes for Bedrock's
   cooldown to clear before retrying (even an admin call right after can fail
   until it clears).
2. **Enable `aws_review` data retention** in the target Region for Bedrock
   Covered Models (such as Claude Opus 5.6), unless the account has ZDR:
   `aws bedrock put-account-data-retention --mode aws_review --region <region>`.

See the **Amazon Bedrock** tab in
[Agent gateway](../../../docs/docs/gateway.md#3-run-agentgateway) for the full
config and CLI commands.

### MCP servers on other ports

The tasks may only connect out on 443. For an MCP server on another port, add a
rule to the `task_security_group_id` output:

```hcl
resource "aws_vpc_security_group_egress_rule" "mcp" {
  security_group_id            = module.agentgateway.task_security_group_id
  referenced_security_group_id = aws_security_group.mcp.id
  ip_protocol                  = "tcp"
  from_port                    = 8000
  to_port                      = 8000
}
```

### Scaling

The service scales by default, as the Cloud Run module does: between
`desired_count` (2) and `max_count` (10) tasks, adding a task when the load
balancer sends each one more than `target_requests_per_task` (600) requests a
minute. Most of a gateway request's time is spent waiting for the model provider,
so CPU stays low even with plenty of traffic, and requests track load better. To
scale on CPU instead, set `scale_on = "cpu"` and `target_cpu_percent` (60).

To run a fixed number of tasks, set `max_count` to `desired_count`:

```hcl
  desired_count = 3
  max_count     = 3
```

How the task count is kept:

- Application Auto Scaling always holds the count, so the next
  `terraform apply` never undoes a scale-out. Changing `desired_count` or
  `max_count` takes effect on apply, and turning scaling on or off does not
  replace the service.
- Adding tasks takes a few minutes: target tracking waits for several minutes of
  load balancer data, and new tasks then start. Set `desired_count` for the
  traffic you expect, and let scaling cover peaks.
- All the tasks share one gateway token, so they count as one gateway in Jennah.
- When a task stops, on scale-in or a deploy, the load balancer stops sending it
  new calls. The task then keeps serving the calls it already has for
  `deregistration_delay` seconds (300 by default) before it stops. Raise it if
  your agents' calls run longer.

Compared with the Cloud Run module, each task has half the CPU (`cpu = 512`,
0.5 vCPU, with 1 GB). Fargate gives 1 vCPU only with 2 GB or more, so for the
same size as a Cloud Run instance set `cpu = 1024` and `memory = 2048`. A task
also has no limit on calls at once, unlike Cloud Run's `max_concurrency`, so a
sudden burst lands on the running tasks until scaling catches up.

### MCP sessions

If your config uses `agentgateway`'s own MCP backends (`mcp:` targets), the
gateway keeps each client's MCP session in the `Mcp-Session-Id` it returns, so any
task can continue it. Without a key that ID is only base64: clients can read the
upstream servers' session IDs in it, and edit them. Give every task the same key,
so the IDs are encrypted and cannot be changed:

```sh
openssl rand -hex 32 | tr -d '\n' > session-key.txt
aws secretsmanager create-secret --name agentgateway/session-key --secret-string file://session-key.txt
```

```hcl
  secrets = {
    # ...
    SESSION_KEY = "arn:aws:secretsmanager:us-east-1:111122223333:secret:agentgateway/session-key-MnOpQr"
  }
```

Changing the key ends every open MCP session, and clients start new ones. Routes
that forward to an MCP server over plain HTTP, as in
[MCP tools that need approval](../../../docs/docs/gateway.md#mcp-tools-that-need-approval),
pass the server's own session IDs through and need no key.

### HTTPS inside your network

Set `certificate_arn` to an ACM certificate to listen on 443 with TLS, and point
your own DNS name at `load_balancer_dns_name` (or an alias to
`load_balancer_zone_id`). Without it, the load balancer listens on HTTP port 80,
and requests carry callers' Jennah API keys in the clear inside your network.

## Inputs

| Name | Default | Description |
| :--- | :--- | :--- |
| `vpc_id` | (required) | VPC to run in. |
| `subnet_ids` | (required) | At least two subnets, in different availability zones. |
| `client_cidrs` | (required) | Networks allowed to call the gateway. Not `0.0.0.0/0`. |
| `secrets` | (required) | Environment variable name to Secrets Manager ARN. Must include `JENNAH_GATEWAY_TOKEN`. |
| `secrets_kms_key_arns` | `[]` | Customer managed KMS keys of those secrets. |
| `name` | `agentgateway` | Name of the resources. |
| `jennah_gateway_address` | `jennah-gw.alphaus.cloud:443` | Jennah's gateway endpoint. Self-hosted Jennah: your own. |
| `config` | the console's config | agentgateway config (YAML). |
| `image` | v1.9.0, pinned by digest | agentgateway image. |
| `desired_count` | `2` | Gateway tasks, and the least when scaling. |
| `max_count` | `10` | Most tasks when scaling. Equal to `desired_count`: a fixed count. |
| `scale_on` | `requests` | `requests` or `cpu`. |
| `target_cpu_percent` | `60` | Average task CPU scaling holds. |
| `target_requests_per_task` | `600` | Requests per task per minute scaling holds. |
| `scale_out_cooldown`, `scale_in_cooldown` | `60`, `300` | Seconds between scaling steps. |
| `deregistration_delay` | `300` | Seconds a stopping task keeps serving its calls. |
| `cpu`, `memory` | `512`, `1024` | Per task. |
| `assign_public_ip` | `false` | For public subnets without NAT. |
| `certificate_arn` | `""` | ACM certificate for HTTPS on 443. |
| `idle_timeout` | `300` | Load balancer idle timeout, seconds. |
| `log_retention_days` | `30` | CloudWatch log retention. |
| `tags` | `{}` | Tags for every resource. |

Outputs: `url`, `load_balancer_dns_name`, `load_balancer_zone_id`,
`task_security_group_id`, `load_balancer_security_group_id`, `log_group_name`,
`cluster_arn`, `service_name`.

## If Jennah cannot be reached

The config fails closed: while the gateway cannot reach Jennah, or after its
token is revoked, it refuses your agents' requests. Keep two or more tasks, and
watch the log group for `ext_authz request failed`.

## Remove it

```sh
terraform destroy
```

Then revoke the gateway token in the console or with
`jnh gateway tokens revoke <token-id>`, and delete the secrets if nothing else
uses them.
