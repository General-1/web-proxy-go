# Cloud lab: the web proxy on AWS

The Lab 2 system (3 DW nodes, reverse proxy with cache and round robin, 2 data
sources, Redis) moved to Amazon Web Services in two stages, with CI/CD and
Infrastructure as Code.

| Lab task | Points | Where |
|---|---|---|
| Option 2: migrate the project to cloud instances, reverse proxy, diagram | 8 | Stage A: `infra/terraform/vm.tf`, `infra/terraform/cloud-init/*`, `scripts/deploy-vms.ps1`, diagram A |
| CI/CD | +1 | `.github/workflows/ci-cd.yml`, `scripts/smoke-test.sh`, `internal/proxy/redisopts_test.go`, `infra/terraform/tests/` |
| Replace instances with containers | +1 | `Dockerfile`, `docker-compose.yml`, Stage B: `infra/terraform/containers.tf` (ECS Fargate), diagram B |
| Use a cloud service | +1 | Amazon ElastiCache (Valkey, Redis-compatible) replaces the self-hosted Redis in both stages; also ECR, ALB, Cloud Map, SSM Parameter Store, CloudWatch Logs |
| Automate infrastructure provisioning | +1 | `infra/terraform/*` (every resource) + cloud-init user data (instance configuration) |

## Service models used

| AWS service | Model | Replaces |
|---|---|---|
| EC2 (Stage A) | IaaS | your laptop running the processes |
| ECS on Fargate (Stage B) | CaaS / PaaS: no servers to manage | the EC2 instances |
| ElastiCache for Valkey | managed service | `docker run redis` |
| Application Load Balancer | managed service (SaaS-like) | nothing: it spreads traffic over the proxy tasks |
| ECR, Cloud Map, SSM, CloudWatch | managed services | local images, `/etc/hosts`, `.env` files, console logs |

## Diagram A: Stage A, EC2 instances (IaaS)

```mermaid
flowchart LR
    user([Client / browser]) -- "HTTP :80" --> nginx
    admin([Admin]) -. "SSH :22 (admin IP only)" .-> nginx

    subgraph aws["AWS eu-north-1, VPC 10.10.0.0/16"]
      subgraph gw["EC2 gateway 10.10.1.10 (Elastic IP), SG: 80 from all, 22 from admin"]
        nginx["nginx :80<br/>(reverse proxy)"] --> proxy["Go proxy :8080<br/>cache + round robin"]
      end
      subgraph dwvm["EC2 dw 10.10.1.20 (no public IP), SG: 8081-8083 and 22 from the gateway only"]
        dw1["dw1 :8081"]
        dw2["dw2 :8082"]
        dw3["dw3 :8083"]
        sa["source-a (JSON)"]
        sb["source-b (XML)"]
        dw1 <-. sync .-> dw2 <-. sync .-> dw3
      end
      redis[("ElastiCache Valkey<br/>TLS + AUTH :6379")]
    end

    proxy -- "round robin" --> dw1 & dw2 & dw3
    proxy -- "cache, client records" --> redis
    sa & sb -- "PUT / GET /update/" --> proxy
```

## Diagram B: Stage B, containers (ECS Fargate)

```mermaid
flowchart LR
    user([Client]) -- HTTP --> alb

    subgraph aws["AWS eu-north-1, VPC 10.10.0.0/16, 2 availability zones"]
      alb{{"Application Load Balancer<br/>health check /proxy/stats"}}
      subgraph ecs["ECS cluster (Fargate), private DNS webproxy.local"]
        p1["proxy task"]
        p2["proxy task"]
        dw1["dw1 service<br/>1 task"]
        dw2["dw2 service<br/>1 task"]
        dw3["dw3 service<br/>1 task"]
        sa["source-a service"]
        sb["source-b service"]
        dw1 <-. "sync dw2.webproxy.local" .-> dw2 <-.-> dw3
      end
      ecr[("ECR<br/>webproxy-dw / -proxy / -source")]
      redis[("ElastiCache Valkey")]
      ssm[("SSM Parameter Store<br/>redis-url (SecureString)")]
      logs[("CloudWatch Logs")]
    end

    alb --> p1 & p2
    p1 & p2 -- "dw1/dw2/dw3.webproxy.local:8081" --> dw1 & dw2 & dw3
    p1 & p2 -- TLS --> redis
    sa & sb -- "proxy.webproxy.local:8080" --> p1
    ecr -. image pull .-> ecs
    ssm -. "REDIS_URL at start" .-> p1
    ecs -. stdout .-> logs
```

Because the cache and client records live in ElastiCache, the proxy is
stateless and runs two tasks behind the load balancer (`proxy_count`). The DW
nodes keep their data in memory, so each runs exactly one task, and the nodes
replicate to each other as in Lab 2.

## Diagram C: CI/CD pipeline

```mermaid
flowchart LR
    dev([git push / pull request]) --> ci & tf
    subgraph gha["GitHub Actions: ci-cd.yml"]
      ci["test job<br/>gofmt, go vet, build,<br/>go test -race,<br/>docker compose + smoke test"]
      tf["terraform job<br/>fmt, validate,<br/>terraform test (mocked AWS)"]
      ci & tf -- "both pass, main only" --> cd["deploy job<br/>OIDC role (no stored keys)<br/>compare with what ECS runs<br/>(no container change: skip to the smoke test)<br/>docker build + push :sha, :latest<br/>new task definitions, rolling update<br/>smoke test on the ALB"]
    end
    cd --> ecr[(ECR)] --> svc[ECS services]
```

A pull request runs only the two check jobs. A failure stops the pipeline, so
nothing is deployed.

A push that changes nothing built into the containers skips the rollout,
which takes about 12 minutes. Examples are documentation, scripts, Terraform
or the command-line client. The deploy job asks ECS which commit its six
services run and which task definitions they use (`scripts/container-changes.sh`
lists what counts). It rolls out when any of these holds:

- the code, the data, the Dockerfile, `go.mod` or the workflow changed since
  that commit;
- a newer task definition exists (from `terraform apply`, or made by hand);
- the last rollout of a service has not completed: it failed, or is still
  running;
- ECS does not run one known commit.

The smoke test runs either way. **Actions > CI/CD > Run workflow** always
rolls out. Use it for changes the check cannot see:

- new `golang` or `distroless` base images. They are pulled only when
  something is rolled out.
- a `terraform apply` that changed the cache's address or password. Tasks
  read the Redis URL from SSM only when they start.

If a push arrives while a manual run is still waiting for another deploy,
GitHub cancels the waiting run. Start it again.

---

## Runbook

Everything below runs in Windows PowerShell from the repository folder.

### 0. Once: account and tools

1. Create an AWS account: <https://aws.amazon.com/free>. Choose the **Free
   plan**: new accounts get credits, and AWS does not charge the card unless
   you upgrade to the Paid plan. The card is only used to check your identity.
2. In the console, open IAM > Users and create a user (e.g. `admin`) with the
   `AdministratorAccess` policy and console access. Use it instead of the root
   account from now on.
3. Tools:

   ```powershell
   winget install -e --id Amazon.AWSCLI
   ```
   ```powershell
   winget install -e --id Hashicorp.Terraform
   ```
   Open a new terminal afterwards so both are on `PATH`.
4. Log the CLI in as that user:

   ```powershell
   aws login --region eu-north-1
   ```

   If your CLI has no `login` command, create an access key for the user
   (IAM > Users > admin > Security credentials) and run `aws configure`
   instead. Check it works:

   ```powershell
   aws sts get-caller-identity
   ```
5. An SSH key at `~/.ssh/id_ed25519.pub` (already there on this machine).

### 1. Stage A: EC2

```powershell
cd infra\terraform
copy terraform.tfvars.example terraform.tfvars
notepad terraform.tfvars
```

Set `admin_cidr` to your IP (`curl.exe https://api.ipify.org`, then add `/32`).
Then:

```powershell
terraform init
```
```powershell
terraform apply
```

ElastiCache takes about 5-10 minutes. Then copy the applications to the
instances and start them:

```powershell
cd ..\..
.\scripts\deploy-vms.ps1
```

The script waits for cloud-init, copies the binaries, starts the systemd
services and ends with a request through the Elastic IP. Demo:

```powershell
go run ./cmd/client list -target http://<gateway_public_ip>
```
```powershell
go run ./cmd/client get -id 1 -target http://<gateway_public_ip>
```
```powershell
ssh -F run\ssh_config webproxy-dw "systemctl status 'webproxy-*' --no-pager"
```

### 2. CI/CD

Give GitHub the (non-secret) values Terraform printed:

```powershell
terraform -chdir=infra\terraform output github_variables
```

Set each one as a repository variable (Settings > Secrets and variables >
Actions > Variables), or with the GitHub CLI:

```powershell
gh variable set AWS_ROLE_ARN --body "<value>"
```

Do the same for `AWS_REGION`, `ECS_CLUSTER`, `ECR_REGISTRY` and `ECR_PREFIX`.
Then push to `main`. The check jobs run, and the deploy job builds the three
images and pushes them to ECR. It stops with a warning that the ECS services
do not exist yet. That is expected: the images have to exist before Stage B.

### 3. Stage B: containers

In `infra\terraform\terraform.tfvars` set `enable_containers = true`. To
replace the instances completely, also set `enable_vms = false`. Then:

```powershell
terraform -chdir=infra\terraform apply
```
```powershell
terraform -chdir=infra\terraform output containers_url
```

Give the tasks a minute or two to start, then:

```bash
scripts/smoke-test.sh http://<containers_url host>
```

From now on every push to `main` that passes the checks is smoke-tested. It
is also rolled out automatically when it changes what runs in the containers
(see Diagram C).

Useful commands:

```powershell
aws ecs list-services --cluster <ECS_CLUSTER>
```
```powershell
aws logs tail /ecs/<ECS_CLUSTER> --follow
```

### 4. Tear down

```powershell
terraform -chdir=infra\terraform destroy
```

Destroy everything once the lab is graded. You can also switch off only
Stage B (`enable_containers = false`, then `apply`) between demos.

## Cost

Rough on-demand prices for eu-north-1 (Stockholm). Check Billing > Free plan / Credits
in the console for real numbers.

| Running | About |
|---|---|
| Stage A: 2 × t3.micro, ElastiCache t4g.micro, Elastic IP, disks | $1-1.5 per day |
| Stage B: 7 Fargate tasks (0.25 vCPU), ALB, ElastiCache, public IPs | $4-5 per day |

On the Free plan this comes out of your credits, so a couple of weeks of
Stage A plus a few demo days of Stage B fit comfortably. Stage B is the
expensive part. If `terraform apply` reports that a service is not available
on the Free plan, the choice is yours: upgrading to the Paid plan keeps the
remaining credits, but after that the card can be charged.

## Notes and limits

- **Secrets.** The ElastiCache AUTH token is generated by Terraform and lives
  in Terraform state. On EC2 it is in `/etc/webproxy/proxy.env` (mode 0640).
  On ECS it is an SSM SecureString injected when the task starts, so it is not
  in the task definition. It is never on a command line or in git. State and
  `terraform.tfvars` are git-ignored, so keep them local. A team would use a
  remote backend (S3).
- **No CI keys.** GitHub Actions assumes an IAM role through OIDC. Only the
  `main` branch of this repository may assume it. The role can only push to
  the three ECR repositories and update ECS services.
- **ElastiCache is private.** It has no public endpoint. Only the gateway
  instance and the ECS tasks can reach it (security groups), always over TLS.
- **No NAT gateway** (it costs about $1 a day). The gateway instance and the
  Fargate tasks have public IPs for outbound traffic. The DW instance has
  none, and it never needs the internet: binaries arrive over SSH.
- **DW data is in memory.** CD restarts the DW services one after the other,
  and each new task pulls the data back from the peers still running. In ECS
  the data sources restart with the original files from the image, so changes
  they wrote back are not kept across deploys.
- **HTTP only.** HTTPS on the load balancer needs a domain and an ACM
  certificate. Port 443 is the next step if you have a domain.
- **Changing task settings.** Terraform does not switch the ECS services to a
  new task definition (CD owns the image tag). After changing arguments in
  `containers.tf`, run `terraform apply`. It registers a new task definition
  revision, and the next pipeline run rolls it out with the current image.
  That run can be any push to `main`, or **Run workflow**. The rollout always
  starts from the newest revision of each family. A revision made by hand in
  the ECS console therefore goes live too, so deregister any you do not want.
