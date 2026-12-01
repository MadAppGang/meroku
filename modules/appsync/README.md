# AppSync module

A GraphQL API with pub/sub subscriptions, and a per-environment choice of how
callers are authenticated.

## Choosing a mode

`auth_mode` is one of `cognito`, `oidc` or `lambda`. What each one actually
verifies, and what it costs:

| | `cognito`<br>`AMAZON_COGNITO_USER_POOLS` | `oidc`<br>`OPENID_CONNECT` | `lambda`<br>`AWS_LAMBDA` |
|---|---|---|---|
| Signature | Yes, by AWS | Yes, by AWS, against the configured issuer's JWKS | Yes, in the authorizer, `RS256` only |
| Issuer (`iss`) | Implicit — the pool is named directly | **Not compared when OIDC is the only mode.** See below | Yes, when `jwt_issuer` is set |
| Audience | `cognito_app_id_client_regex`, matched against `aud` (ID token) or `client_id` (access token). **Unset accepts every app client in the pool** | `oidc_client_id`, matched against `aud` falling back to `azp`. Unset accepts any audience from that issuer | Yes, when `jwt_audience` is set |
| Several audiences | Yes — pipe-separated, `1F4G9H\|1J6L4B` | Yes — pipe-separated, `1F4G9H\|1J6L4B` | Yes — comma-separated |
| Any other claim (`role`, `tenant_id`, `scope`) | No | No | **Yes — `required_claims`** |
| Runs a Lambda | No | No | Yes, on every uncached request |
| Cold starts | None | None | Yes |
| Cost | AppSync request pricing only | AppSync request pricing only | Plus Lambda invocations and duration |

Read it this way:

- **Needing several audiences does not select `lambda`.** Both native modes take
  a pipe-separated list of client identifiers.
- **Needing to check a claim other than issuer and audience does select
  `lambda`.** That is the one thing neither native mode can do.
- If this environment already has a Cognito user pool, `cognito` is the natural
  choice and costs nothing to run.
- For an external provider that publishes an OIDC discovery document, `oidc` is
  the natural choice — again with no Lambda.

An absent `auth_mode` means `lambda`, because that is what this module hardcoded
before the setting existed.

## Issuer validation in single-mode OIDC

From the AppSync
[authorization and authentication docs](https://docs.aws.amazon.com/appsync/latest/devguide/security-authz.html):

> If an API is configured with multiple authorization types, AWS AppSync
> validates the issuer (iss claim) present in the JWT token from request headers
> by comparing it against the issuer URL specified in the API configuration.
> However, when an API is configured with only OPENID_CONNECT authorization, AWS
> AppSync skips this issuer URL validation step.

So on an API whose only authorization type is `OPENID_CONNECT`, the `iss` claim
is not compared against `oidc_issuer`.

What still holds: AppSync discovers the signing keys from **that** issuer, so a
token signed by an unrelated provider fails signature verification and is
rejected. This is not an open door.

What does not hold: `iss` itself is not asserted. If your provider mints tokens
carrying different `iss` values from the same signing keys, those are not
rejected on that basis.

Do not work around this by attaching an API key to trip the multi-mode path.
Adding an API key to gain a stricter issuer check would trade a narrow gap for an
unauthenticated bypass — the exact mistake this module already made once. If your
threat model needs `iss` asserted, use `auth_mode = "lambda"`, whose authorizer
enforces `jwt_issuer` directly.

`AWS_IAM` is a legitimate second type with no bypass (see [AWS_IAM](#aws_iam)).
Enabling it on an API with no other additional mode moves the API into the
multi-mode path, so `iss` starts being compared with `oidc_issuer`.

## Additional authorization providers

Each provider below is attached only when asked for. Once any additional
provider is attached, AppSync applies `auth_mode` only to fields that carry no
auth directive; a field that carries directives accepts only the modes it names.

### The API key

`api_key_enabled` defaults to `false`.

An API key is an unattributable bearer credential that **bypasses `auth_mode`
entirely**: whoever holds it reaches every field the schema marks `@aws_api_key`
without presenting a token, so no issuer, audience, signature or claim check
applies to them. In the bundled `schema.graphql` that is the `publishCustomerUpdate`
mutation and the `CustomerUpdate` type (which also carries `@aws_lambda`).
`Channel`, `publish`, `getChannel`, `getCustomerUpdate`, `subscribe` and
`subscribeToCustomerUpdates` carry no directive and accept only `auth_mode`. This
module used to create a key for every deployment and export it, which made the
authorizer decorative.

Enable it only for an API that is genuinely public, or for the length of a
migration, and shorten `api_key_expiration_days` when you do.

The expiry is derived from a rotation timestamp held in state
(`time_rotating.api_key`), not from `timestamp()`. The old expression
re-evaluated on every plan and proposed a change on every apply — permanent
drift that trains people to ignore diffs. Terraform now extends the expiry in
place once the key is halfway through its life.

### AWS_IAM

`iam_auth_enabled` defaults to `false`. Set it to `true` to attach an `AWS_IAM`
provider beside `auth_mode`, for callers such as ECS task roles and Lambdas that
sign requests with SigV4. Unlike an API key, it is attributable and grants
nothing on its own: a caller gets through only when its role has
`appsync:GraphQL` on the field **and** the field is marked `@aws_iam`.

**A subscription field must not carry `@aws_iam` unless every IAM principal in
the account allowed `appsync:GraphQL` on it may receive every frame.** An IAM
identity is a role, not an end user, so no resolver can bind it to a customer.

**The bundled schema marks no field `@aws_iam`**, so with it every SigV4 request
is refused (meroku raises the `appsync_iam_bundled_schema` warning). Supply a
custom schema that marks the fields IAM callers may use with `@aws_iam`, and the
fields users must still reach with the `auth_mode` directive: `@aws_oidc`,
`@aws_cognito_user_pools` or `@aws_lambda`. Return types are checked too, so a
payload type needs every mode that reaches it.

In a meroku env, `pubsub_appsync.schema: true` deploys
`custom/appsync/schema.graphql` in place of the bundled schema, and
`pubsub_appsync.resolvers: true` deploys `custom/appsync/vtl_templates.yaml` in
place of the bundled resolvers. The two are chosen separately. A custom schema
used with the bundled resolvers must keep every field they attach to:
`Mutation.publish`, `Mutation.publishCustomerUpdate` and
`Subscription.subscribeToCustomerUpdates`. Every schema also needs a `Query` type.
Outside meroku, pass the files as `schema_file` and `vtl_templates_yaml`.

#### Example: IAM publishers, OIDC subscribers

A complete `custom/appsync/schema.graphql` for an `oidc` API with no API key,
used with the bundled resolvers. ECS tasks publish with SigV4; users subscribe
with their OIDC token. It is the bundled schema with `@aws_iam` and `@aws_oidc`
in place of `@aws_api_key` and `@aws_lambda`, which name modes this API does not
have:

```graphql
type Channel @aws_iam @aws_oidc {
	customerId: String
	data: AWSJSON
}

type CustomerUpdate @aws_iam @aws_oidc {
	customerId: String
	updateType: CustomerUpdateType
}

enum CustomerUpdateType {
	PRODUCT_TRADE
	BANK_TRANSACTION
	ALL
	WEALTH
	KYC_UPDATE
	TRANSACTIONS
}

type Mutation {
	publish(customerId: String!, data: AWSJSON!): Channel
		@aws_iam
	publishCustomerUpdate(customerId: String!, updateType: CustomerUpdateType!): CustomerUpdate
		@aws_iam
}

type Query {
	getChannel: Channel
		@aws_oidc
	getCustomerUpdate: CustomerUpdate
		@aws_oidc
}

type Subscription {
	subscribeToCustomerUpdates(customerId: String!): CustomerUpdate
		@aws_subscribe(mutations: ["publishCustomerUpdate"])
		@aws_oidc
	subscribe(customerId: String!): Channel
		@aws_subscribe(mutations: ["publish"])
		@aws_oidc
}
```

Every field names the modes that may call it, because with an additional type a
field that carries directives accepts only those modes. The bundled
`subscribeToCustomerUpdates` resolver compares the argument with
`resolverContext.hankoId`, which only the Lambda authorizer sets, so on an `oidc`
API it refuses every subscriber whatever the directives say.

`@aws_oidc` controls only who may call a field. On `subscribe`, `customerId` is
a filter, not access control: any authenticated subscriber can pass any
customer's ID and receive that customer's events. Use the resolver-free
`subscribe` only for events every authenticated subscriber may receive.
Customer-scoped events need a subscription resolver (`pubsub_appsync.resolvers:
true`) that checks the caller's identity is entitled to the requested customer
and rejects the subscription otherwise; see
[AppSync real-time data](https://docs.aws.amazon.com/appsync/latest/devguide/aws-appsync-real-time-data.html).

#### Example: IAM publishers, Lambda-authorized subscribers

The same split on a `lambda` API with no API key, with subscriptions bound to the
caller. `custom/appsync/schema.graphql`:

```graphql
type Channel @aws_iam @aws_lambda {
	customerId: String
	data: AWSJSON
}

type CustomerUpdate @aws_iam @aws_lambda {
	customerId: String
	updateType: CustomerUpdateType
}

enum CustomerUpdateType {
	PRODUCT_TRADE
	BANK_TRANSACTION
	ALL
	WEALTH
	KYC_UPDATE
	TRANSACTIONS
}

type Mutation {
	publish(customerId: String!, data: AWSJSON!): Channel
		@aws_iam
	publishCustomerUpdate(customerId: String!, updateType: CustomerUpdateType!): CustomerUpdate
		@aws_iam
}

type Query {
	getChannel: Channel
		@aws_lambda
	getCustomerUpdate: CustomerUpdate
		@aws_lambda
}

type Subscription {
	subscribeToCustomerUpdates(customerId: String!): CustomerUpdate
		@aws_subscribe(mutations: ["publishCustomerUpdate"])
		@aws_lambda
	subscribe(customerId: String!): Channel
		@aws_subscribe(mutations: ["publish"])
		@aws_lambda
}
```

`custom/appsync/vtl_templates.yaml` (`pubsub_appsync.resolvers: true`). It
replaces the bundled file whole, so it carries both mutation resolvers as
bundled and gives each subscription a resolver that admits a subscriber only to
its own `customerId`:

```yaml
Mutation:
  publish:
    request: |-
      {
        "version": "2017-02-28",
        "payload": {
          "customerId": "$context.arguments.customerId",
          "data": $util.toJson($context.arguments.data)
        }
      }
    response: |-
      $util.toJson($context.result)
  publishCustomerUpdate:
    request: |-
      {
        "version": "2017-02-28",
        "payload": {
          "customerId": "$context.arguments.customerId",
          "updateType": "$context.arguments.updateType"
        }
      }
    response: |-
      $util.toJson($context.result)

Subscription:
  subscribeToCustomerUpdates:
    request: |-
      #if($context.identity.resolverContext.sub == $context.arguments.customerId)
      {
        "version": "2018-05-29",
        "payload": {}
      }
      #else
      $util.unauthorized()
      #end
    response: |-
      $util.toJson($context.result)
  subscribe:
    request: |-
      #if($context.identity.resolverContext.sub == $context.arguments.customerId)
      {
        "version": "2018-05-29",
        "payload": {}
      }
      #else
      $util.unauthorized()
      #end
    response: |-
      $util.toJson($context.result)
```

Each top-level key is a GraphQL type and each entry under it a field, attached to
the `None` data source; a field with no entry gets no resolver. In `lambda` mode
the bundled authorizer verifies the JWT and passes its `sub` to resolvers as
`$context.identity.resolverContext.sub`, so the comparison is against a subject
the module verified. AppSync also gives resolvers a verified
`$context.identity.sub` in `oidc` and `cognito` modes, but no bundled resolver
reads it; there, a customer-scoped subscription needs a resolver you write
against that field. This setup assumes a customer's ID is the token's `sub`.

#### Building the API ARN for a grant

The module has no ARN output. Build the ARN from `module.appsync.api_id`. One
field is
`arn:<partition>:appsync:<region>:<account>:apis/<api_id>/types/<Type>/fields/<field>`.

**In a meroku env**, custom Terraform is appended to the generated `main.tf`, and
that file already declares `data "aws_region" "current"` and
`data "aws_caller_identity" "current"`. Declaring them again fails with a
duplicate data source error, so reuse them and declare only the partition:

```hcl
data "aws_partition" "current" {}

locals {
  appsync_api_arn = "arn:${data.aws_partition.current.partition}:appsync:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:apis/${module.appsync.api_id}"
}
```

If the project's custom Terraform already declares `data "aws_partition"`, reuse
that one instead.

**Outside meroku**, a root module that uses this module directly and declares
none of the three adds `data "aws_region" "current" {}` and
`data "aws_caller_identity" "current" {}` beside the partition.

`data.aws_region.current.region` is the hashicorp/aws 6.x attribute (`.name` is
deprecated). The task role's policy then grants the field:

```hcl
data "aws_iam_policy_document" "appsync_publish" {
  statement {
    actions   = ["appsync:GraphQL"]
    resources = ["${local.appsync_api_arn}/types/Mutation/fields/publish"]
  }
}
```

#### Existing callers on the first additional type

Once an API has an additional type, a field that carries directives accepts only
the modes it names. On an API with no API key, `AWS_IAM` is the first additional
type, so existing callers can lose fields. With the bundled schema,
`publishCustomerUpdate` becomes API-key only for every `auth_mode`, and on an
`oidc` or `cognito` API `getCustomerUpdate` and `subscribeToCustomerUpdates` are
lost too, because `CustomerUpdate` is `@aws_api_key @aws_lambda`. A custom schema
must name the `auth_mode` directive on every field its users call. An API that
already has `api_key_enabled = true` is multi-mode already, and nothing changes
for its callers.

#### OIDC: the issuer check starts

On an `oidc` API with no API key, attaching `AWS_IAM` makes the API multi-mode,
so AppSync starts comparing each token's `iss` claim with `oidc_issuer` (see
[Issuer validation in single-mode OIDC](#issuer-validation-in-single-mode-oidc)).
Subscribers whose tokens carry a different `iss` are rejected from that deploy
on. AWS does not document how strict the comparison is, so treat a difference
such as a trailing slash as a risk. Check the exact `iss` your provider mints
before enabling. An API that already has `api_key_enabled = true` already
compares `iss`, and nothing changes for its callers.

The check starts when the API gets its first additional provider, whichever
schema it serves, bundled or custom. meroku's `appsync_iam_bundled_schema`
warning names it only with the bundled schema, so on a custom schema nothing
warns you: check the `iss` before the first deploy.

#### Cognito: `@aws_auth`

The [additional authorization modes](https://docs.aws.amazon.com/appsync/latest/devguide/security-authz.html#using-additional-authorization-modes)
section of the AppSync docs says: "You can't use the @aws_auth directive along
with additional authorization modes. Instead, use the @aws_cognito_user_pools
directive in place of @aws_auth, with the same arguments." It adds that AppSync
enforces `@aws_cognito_user_pools` only when the API has additional modes, and
`@aws_auth` when it is Cognito-only.

There is no safe order for that change on a schema that restricts fields with
`@aws_auth`:

1. **Replacing `@aws_auth` first.** While the API is still Cognito-only, AppSync
   does not enforce the `@aws_cognito_user_pools` group arguments, so until the
   additional mode is attached, with `cognito_default_action = "ALLOW"` (the
   default, and what a meroku env uses), every user the pool authenticates
   reaches those fields.
2. **Doing both in one apply.** One apply is not atomic. The AWS provider updates
   the API (attaching `AWS_IAM`) before it uploads the changed schema, so for
   that window the API is multi-mode with a schema that still carries
   `@aws_auth`, and AWS does not document what it enforces then.

A Cognito API whose schema restricts fields by group therefore needs its own
migration, verified in a non-production env, before it turns this on. A schema
without `@aws_auth`, including the bundled one, is unaffected by this
`@aws_auth` incompatibility; the field changes in
[Existing callers on the first additional type](#existing-callers-on-the-first-additional-type)
still apply. meroku does not scan the schema.

## Examples

Cognito, accepting only two of the pool's app clients:

```hcl
module "appsync" {
  source  = "./modules/appsync"
  project = "myapp"
  env     = "dev"

  auth_mode                   = "cognito"
  cognito_user_pool_id        = module.cognito.user_pool_id
  cognito_app_id_client_regex = "1F4G9H|1J6L4B"
}
```

OIDC:

```hcl
module "appsync" {
  source  = "./modules/appsync"
  project = "myapp"
  env     = "dev"

  auth_mode      = "oidc"
  oidc_issuer    = "https://your-tenant.example.com"
  oidc_client_id = "1F4G9H|1J6L4B"
}
```

Lambda authorizer with a claim policy — the case the native modes cannot express:

```hcl
module "appsync" {
  source  = "./modules/appsync"
  project = "myapp"
  env     = "dev"

  auth_mode    = "lambda"
  jwks_uri     = "https://your-tenant.example.com/.well-known/jwks.json"
  jwt_issuer   = "https://your-tenant.example.com"
  jwt_audience = "https://api.example.com/"

  required_claims = {
    tenant_id = []                 # must be present
    role      = ["admin", "ops"]   # must be one of these
  }
}
```

See `auth_lambda/README.md` for the authorizer's behaviour, logging and security
rationale.

## Outputs

| Output | Notes |
|---|---|
| `api_url` | GraphQL endpoint |
| `api_id` | AppSync API id. Build the API ARN from it for `appsync:GraphQL` grants (see [AWS_IAM](#aws_iam)) |
| `auth_mode` | The mode actually deployed |
| `api_key` | **Null unless `api_key_enabled` is true.** Sensitive |

## What is created per mode

`cognito` and `oidc` create no Lambda, no IAM execution role, no CloudWatch log
group for an authorizer and run no `yarn install` during `terraform apply`. Only
`lambda` mode builds and deploys `auth_lambda/`.
