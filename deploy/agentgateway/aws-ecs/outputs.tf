output "url" {
  description = "The gateway's address inside your network. Point your agents' base URL here."
  value       = "${local.https ? "https" : "http"}://${aws_lb.this.dns_name}"
}

output "load_balancer_dns_name" {
  description = "The internal load balancer's DNS name, for your own DNS record."
  value       = aws_lb.this.dns_name
}

output "load_balancer_zone_id" {
  description = "The load balancer's hosted zone, for a Route 53 alias record."
  value       = aws_lb.this.zone_id
}

output "task_security_group_id" {
  description = "The tasks' security group. Add egress rules here for MCP servers on ports other than 443."
  value       = aws_security_group.task.id
}

output "load_balancer_security_group_id" {
  description = "The load balancer's security group."
  value       = aws_security_group.lb.id
}

output "log_group_name" {
  description = "CloudWatch log group of the gateway."
  value       = aws_cloudwatch_log_group.this.name
}

output "cluster_arn" {
  description = "The ECS cluster."
  value       = aws_ecs_cluster.this.arn
}

output "service_name" {
  description = "The ECS service."
  value       = aws_ecs_service.this.name
}
