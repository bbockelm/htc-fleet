# htc-zygote

Run HTCondor execution points on machines that other people own, and manage
them from one place.

| | |
|---|---|
| `htc-zygote` | Runs on each host. Enrolls it, then keeps its containers as the service asks. |
| `htc-fleetd` | The web service. People sign in to authorize hosts; staff choose what each host runs. |
| `htc-release` | Makes and signs releases. |

A release is a signed set of containers and configuration templates. The
service picks a release for each host and supplies values for the variables the
release declares. The signing key is kept away from the service, so the service
cannot make a host run anything that was not signed.

The packages [`release`](release/release.go) and [`api`](api/api.go) define
what the parts agree on.
