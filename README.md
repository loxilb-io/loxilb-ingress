[![Docker-Multi-Arch](https://github.com/loxilb-io/loxilb-ingress/actions/workflows/docker-multiarch.yml/badge.svg)](https://github.com/loxilb-io/loxilb-ingress/actions/workflows/docker-multiarch.yml) [![K3s-Loxi-Ingress-Sanity-CI](https://github.com/loxilb-io/loxilb/actions/workflows/k3s-loxi-ingress.yml/badge.svg)](https://github.com/loxilb-io/loxilb/actions/workflows/k3s-loxi-ingress.yml)   

## How to run loxilb-ingress

In Kubernetes, there is usually a lot of overlap between network load-balancer and an Ingress functionality. This creates a lot of confusion. Overall, the differences between an Ingress and a load-balancer service can be categorized as follows:

| Feature       | Ingress       | Load-balancer |
| ------------- | ------------- |-------------- |
| Protocol      | HTTP level (Layer7)  | Network Layer4   |
| Additional Features | Ingress Rules, Resource-Backends, | Based on L4 Session Params |
||Path-Types, HostName   |   |
| Yaml Manifest| apiVersion: networking.k8s.io/v2 | type: LoadBalancer|

When using Ingress, the clients connect to one of the pods through Ingress. The clients first perform a DNS lookup which returns IP address of the ingress. This IP address is usually funnelled through a L4 Load-balancer. The client sends a HTTP(s) request to Ingress specifying URL, hostname and other HTTP headers. Based on the HTTP payload, the ingress finds an associated Service and its EndPoint Objects. The Ingress then forwards the client's request to appopriate pod. It can also serve as HTTS termination point or as a mTLS hub.

<img src="https://github.com/user-attachments/assets/b8d0f0a0-c298-492e-8647-7c5936a87ea9" width="500" >


With Kubernetes ingress, we can expose multiple paths with the same service IP. This might be helpful if one is using public cloud, where one has to pay for managed LB services. Hence, creating a single service and exposing mulitple URL paths might be optimal in such use-cases.

loxilb-ingress is optimized for cases which require long-lived connections and https termination with eBPF.

### Getting Started

The following getting started example is  based on  [K3s](https://k3s.io/) as the kubernetes platform but should work on any kubernetes implementation or distribution like EKS, GKE etc but should work well with any. We will use K3s as the kubernetes platform.

### Install K3s
```
curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC="--disable traefik,servicelb" K3S_KUBECONFIG_MODE="644" sh -
```

### Install loxilb as a L4 service LB

Follow any of the getting started [guides](https://github.com/loxilb-io/loxilb?tab=readme-ov-file#getting-started) as per requirement. In this example, we will run loxilb-lb in external mode. Check all the pods are up and running as expected :

```
$ kubectl get pods -A
NAMESPACE     NAME                                     READY   STATUS    RESTARTS   AGE
kube-system   coredns-6799fbcd5-cp5lv                  1/1     Running   0          3h26m
kube-system   kube-loxilb-755f6fb85-gbg7f              1/1     Running   0          3h26m
kube-system   local-path-provisioner-6f5d79df6-47n2b   1/1     Running   0          3h26m
kube-system   metrics-server-54fd9b65b-b6c6x           1/1     Running   0          3h26m
```

### Prepare TLS/SSL certificates for Ingress

Self-signed TLS/SSL certificates and private keys can be built using various tools like [OpenSSL](https://www.openssl.org) or [Minica](https://github.com/jsha/minica). Basically, one will need to have two files -  server.crt and server.key  for loxilb-ingress usage. Once these files are in place, a Kubernetes secret can be created using the following yaml:
```
apiVersion: v1
data:
  server.crt: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUI3RENDQVhPZ0F3SUJBZ0lJU.....
  server.key: LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1JRzJBZ0VBTUJBR0J5cUdTTTQ5Q.....
kind: Secret
metadata:
  creationTimestamp: null
  name: loxilb-ssl
  namespace: kube-system
type: Opaque
```

Please note the above are just dummy values but they need to be in base64 format. How do you get the base64 values from server.crt and server.key files ?

```
$ base64 server.crt
LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUI3RENDQVhPZ0F3SUJBZ0lJU.....
$ base64 server.key
LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1JRzJBZ0VBTUJBR0J5cUdTTTQ5Q.....
```

After applying the yaml, we can check the created secret :
```
$ kubectl get secret -n kube-system loxilb-ssl
NAME         TYPE     DATA   AGE
loxilb-ssl   Opaque   2      106m
```

In the subsequent steps, this secret ```loxilb-ssl``` will be used throughout.


### Install loxilb-ingress

```
kubectl apply -f https://raw.githubusercontent.com/loxilb-io/loxilb-ingress/main/manifests/loxilb-ingress-deploy.yml
```

Check status of running pods :
```
$ kubectl get pods -A
NAMESPACE       NAME                                        READY   STATUS      RESTARTS   AGE
kube-system   coredns-6799fbcd5-cp5lv                  1/1     Running   0          3h26m
kube-system   kube-loxilb-755f6fb85-gbg7f              1/1     Running   0          3h26m
kube-system   local-path-provisioner-6f5d79df6-47n2b   1/1     Running   0          3h26m
kube-system   loxilb-ingress-hn5ld                     1/1     Running   0          61m
kube-system   metrics-server-54fd9b65b-b6c6x           1/1     Running   0          3h26m
```

### Install service, backend app and ingress rules

* Create a LB service for exposing ingress ports

```
apiVersion: v1
kind: Service
metadata:
  name: loxilb-ingress-manager
  namespace: kube-system
  annotations:
    loxilb.io/lbmode: "onearm"
spec:
  externalTrafficPolicy: Local
  loadBalancerClass: loxilb.io/loxilb
  selector:
    app.kubernetes.io/instance: loxilb-ingress
    app.kubernetes.io/name: loxilb-ingress
  ports:
    - name: http
      port: 80
      protocol: TCP
      targetPort: 80
    - name: https
      port: 443
      protocol: TCP
      targetPort: 443
  type: LoadBalancer
```

Check the services created :

```
$ kubectl get svc -A
NAMESPACE     NAME                     TYPE           CLUSTER-IP     EXTERNAL-IP        PORT(S)                      AGE
default       kubernetes               ClusterIP      10.43.0.1      <none>             443/TCP                      3h28m
kube-system   kube-dns                 ClusterIP      10.43.0.10     <none>             53/UDP,53/TCP,9153/TCP       3h28m
kube-system   loxilb-ingress-manager   LoadBalancer   10.43.136.1    llb-192.168.80.9   80:31686/TCP,443:31994/TCP   62m
kube-system   metrics-server           ClusterIP      10.43.236.60   <none>             443/TCP                      3h28m
```

At this point of time, all services exposed via ingress can be accessed via "192.168.80.9". This IP could be different as per use-case and scenario. This IP can then be associated with DNS for name based access.


* Create backend apps for ```domain1.loxilb.io``` and configure ingress rules with the following yaml :   
```
apiVersion: apps/v1
kind: Deployment
metadata:
  name: site
spec:
  replicas: 1
  selector:
    matchLabels:
      name: site-handler
  template:
    metadata:
      labels:
        name: site-handler
    spec:
      containers:
        - name: blog
          image: ghcr.io/loxilb-io/nginx:stable
          imagePullPolicy: Always
          ports:
            - containerPort: 80
---
apiVersion: v1
kind: Service
metadata:
  name: site-handler-service
spec:
  ports:
    - name: http
      port: 80
      protocol: TCP
      targetPort: 80
  selector:
    name: site-handler
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: site-loxilb-ingress
spec:
  ingressClassName: loxilb
  tls:
  - hosts:
    - domain1.loxilb.io
    secretName: loxilb-ssl
  rules:
  - host: domain1.loxilb.io
    http:
      paths:
        - path: /
          pathType: Prefix
          backend:
            service:
              name: site-handler-service
              port:
                number: 80
```

Double check status of pods, services and ingress:

```
$ kubectl get pods -A
NAMESPACE     NAME                                     READY   STATUS    RESTARTS   AGE
default       site-869fd54548-t82bq                    1/1     Running   0          64m
kube-system   coredns-6799fbcd5-cp5lv                  1/1     Running   0          3h31m
kube-system   kube-loxilb-755f6fb85-gbg7f              1/1     Running   0          3h31m
kube-system   local-path-provisioner-6f5d79df6-47n2b   1/1     Running   0          3h31m
kube-system   loxilb-ingress-hn5ld                     1/1     Running   0          66m
kube-system   metrics-server-54fd9b65b-b6c6x           1/1     Running   0          3h31m

$ kubectl get svc -A
NAMESPACE     NAME                     TYPE           CLUSTER-IP     EXTERNAL-IP        PORT(S)                      AGE
default       kubernetes               ClusterIP      10.43.0.1      <none>             443/TCP                      3h31m
default       site-handler-service     ClusterIP      10.43.101.77   <none>             80/TCP                       64m
kube-system   kube-dns                 ClusterIP      10.43.0.10     <none>             53/UDP,53/TCP,9153/TCP       3h31m
kube-system   loxilb-ingress-manager   LoadBalancer   10.43.136.1    llb-192.168.80.9   80:31686/TCP,443:31994/TCP   65m
kube-system   metrics-server           ClusterIP      10.43.236.60   <none>             443/TCP                      3h31m


$ kubectl get ingress -A
NAMESPACE   NAME                  CLASS    HOSTS               ADDRESS   PORTS     AGE
default     site-loxilb-ingress   <none>   domain1.loxilb.io             80, 443   65m
```


We can for the above example and create backend apps for other hostnames e.g. ```domain2.loxilb.io``` and configure ingress rules.

## Testing the ingress 

If you are testing locally you can simply add the following for dns resolution in your bastion/host :

```
$ tail -n 2  /etc/hosts
192.168.80.9   domain1.loxilb.io

```
The above step is similar to adding A records in a DNS like route53.

* Finally, try to access the service "domain1.loxilb.io" :
```
$ curl -H "HOST: domain1.loxilb.io" https://domain1.loxilb.io
<!DOCTYPE html>
<html>
<head>
<title>Welcome to nginx!</title>
<style>
html { color-scheme: light dark; }
body { width: 35em; margin: 0 auto;
font-family: Tahoma, Verdana, Arial, sans-serif; }
</style>
</head>
<body>
<h1>Welcome to nginx!</h1>
<p>If you see this page, the nginx web server is successfully installed and
working. Further configuration is required.</p>

<p>For online documentation and support please refer to
<a href="http://nginx.org/">nginx.org</a>.<br/>
Commercial support is available at
<a href="http://nginx.com/">nginx.com</a>.</p>

<p><em>Thank you for using nginx.</em></p>
</body>
</html>
```

## Checking which Pods have installed an Ingress

Each loxilb-ingress Pod installs every Ingress into its own loxilb. After a Pod has installed an Ingress, it writes the Ingress's `metadata.generation` to an annotation named after the Pod:

```
$ kubectl get ingress site -o jsonpath='{.metadata.generation}{"\n"}{.metadata.annotations}{"\n"}'
2
{"loxilb.io/programmed.loxilb-ingress-x7k2p":"2","loxilb.io/programmed.loxilb-ingress-m4q9z":"1"}
```

Here `loxilb-ingress-x7k2p` serves the current spec, and `loxilb-ingress-m4q9z` hasn't installed it yet.

* The value is written only after the rules are installed. If some paths' backends can't be resolved yet (no Service, no such port, or no endpoints), the other paths are installed and the value is written; those paths can't be served until their backends are ready. A Pod removes its annotation when it can't install any path of the Ingress, when a path of the Ingress is served by an older Ingress or waits for the rule of the Ingress that had it before (see [Ingresses with the same host and path](#ingresses-with-the-same-host-and-path)), or when it removes the rules.
* When a container restarts, it removes its annotations at startup and writes them again after it reinstalls the rules. Annotations of Pods that no longer exist are left in place.
* Pods that report carry the label `loxilb.io/programmed-report: "v1"`. Reporting needs the `POD_NAME` env and `patch` on `ingresses`, both in [manifests/loxilb-ingress-deploy.yml](manifests/loxilb-ingress-deploy.yml).
* The Pod name must be 52 characters or shorter, because the part of the key after `loxilb.io/` can be at most 63 characters. A Pod with a longer name logs an error and doesn't report.
* A Pod that leaves out the HTTPS paths of an Ingress for the client certificate setting of port 443 also writes why, under `loxilb.io/client-cert-conflict.<Pod name>` (see [Client certificates (mTLS)](#client-certificates-mtls)).

## Backends that aren't ready and Pod readiness

* A path whose backend can't be resolved yet is left out, and the other paths of the Ingress stay installed. The Ingress is reconciled again every 5 seconds until all of its paths are installed.
* A loxilb-ingress Pod becomes Ready once its loxilb answers and every loxilb Ingress that existed when the controller started has been reconciled once. An Ingress that fails counts once it has been tried, so it doesn't keep Pods NotReady. The check is served at `:8081/readyz` and used by the `readinessProbe` in [manifests/loxilb-ingress-deploy.yml](manifests/loxilb-ingress-deploy.yml).
* When the Pods behind a backend Service change, the Ingresses that use the Service are reconciled right away. Every Ingress is also reconciled every 30 seconds.
* When loxilb doesn't take the rules of an Ingress, the Ingress gets a `RulesNotInstalled` Warning event with the error, and it is tried again.

## Path types

| `pathType` | Requests the path gets |
|---|---|
| `Exact` | Those for the path as it is written. `/app` doesn't get `/app/`. |
| `Prefix` | Those for the path and for everything below it: `/app` gets `/app`, `/app/` and `/app/page`, not `/application`. A `/` at the end makes no difference: `/app/` is the same path as `/app`. |
| `ImplementationSpecific` | The same as `Prefix`. The path is taken as it is written: regular expressions and wildcards aren't supported. Without a path it gets every request. |

A host and path has one backend, whatever the path type: `Exact` `/app` and `Prefix` `/app` can't go to two backends. See the next section for which of them gets the path.

## Ingresses with the same host and path

loxilb sends the requests for a host and path on a port to one backend, and the path type doesn't change that. A Pod puts the HTTP rules of every Ingress on port 80 and the HTTPS rules on port 443, so two Ingresses with the same host and path on a port ask for the same thing. The path goes to the oldest of them (by creation time, then namespace and name).

* The other Ingress leaves that path out and installs its other paths. It gets a `PathConflict` Warning event that names the Ingress serving the path, and it isn't reported as programmed.
* When the Ingress that has the path is deleted or no longer asks for it, the next oldest gets it right away. If the two ask for the path with different path types, this can take up to 5 seconds, and the Ingress that gets the path isn't reported as programmed until its rule is installed.
* The oldest Ingress keeps the path also while its backend isn't ready. The path then isn't served.
* The same path with another path type is the same path: `Exact` `/app` in one Ingress and `Prefix` `/app` or `/app/` in another conflict. `Exact` `/app/` is another path.
* The same path on the other port (one Ingress with TLS for the host and one without) is another rule.
* An Ingress that lists a host and path more than once gets one rule for it: a `Prefix` path rather than an `Exact` one, because the `Prefix` path gets the requests of the `Exact` path as well, and otherwise the path listed first. A path left out that names another backend gets a `PathConflict` Warning event that tells which path is used. The Ingress is still reported as programmed.
* Ingresses are told apart by port, host and path only. Ingresses that kube-loxilb makes for different Gateways share the Pod's two ports, so they conflict in the same way.

## Client certificates (mTLS)

An Ingress asks for client certificates with these annotations. All its paths are then HTTPS paths, also those of hosts that aren't in `spec.tls`.

| Annotation | Value |
|---|---|
| `loxilb.io/mtls-frontend-mode` | `optional` or `required`. Without it, or with `disabled`, no client certificate is asked for. |
| `loxilb.io/mtls-frontend-secret` | A Secret in the Ingress's namespace with the client CA bundle (PEM) under `client-ca.crt`, or else `server.crt`. |
| `loxilb.io/mtls-frontend-require-cn` | `"true"` to check the CN of the client certificate. |
| `loxilb.io/mtls-frontend-cn-pattern` | The CN to check against. Needed with `require-cn`. |

loxilb verifies client certificates the same way for all the rules of a port, and a Pod puts the HTTPS paths of every Ingress on port 443. So the Ingresses with HTTPS paths (`spec.tls` hosts or the annotations above) share one setting: the mode, the client CA and the CN check.

* Port 443 follows the oldest Ingress with HTTPS paths (by creation time, then namespace and name). An Ingress whose annotations can't be used, for example because its Secret is missing, installs nothing and doesn't count.
* An Ingress with another setting doesn't install its HTTPS paths. It gets a `ClientCertConflict` Warning event that names the Ingress the port follows and what differs, and it isn't reported as programmed. Its HTTP paths are installed. When the Ingress the port follows changes or is deleted, the others are tried again right away.
* Each Pod that leaves the HTTPS paths out also writes why on the Ingress, next to its programmed mark (see [Checking which Pods have installed an Ingress](#checking-which-pods-have-installed-an-ingress)):

  ```
  loxilb.io/client-cert-conflict.loxilb-ingress-x7k2p: {"generation":3,"owner":"default/secure","differ":["mode"],"paths":1}
  ```

  * `generation` is the `metadata.generation` of the Ingress the Pod decided on, `owner` the Ingress the port follows, `differ` what this Ingress asks for otherwise (`mode`, `client CA`, `CN check`, as in the event), and `paths` the number of HTTPS paths left out.
  * The Pod removes it once it no longer leaves the paths out for this reason, when the Ingress leaves the loxilb class, and when it installs nothing of the Ingress because the Ingress's mTLS annotations can't be used. It removes its annotations when its container starts, and writes one again if someone else removes or changes it. A Pod's programmed mark and this annotation are never on the Ingress at the same time.
  * `generation` changes only with the spec of this Ingress. Changing its client certificate annotations, or anything of the Ingress the port follows, doesn't change it, so until a Pod has reconciled the Ingress again, its annotation can describe how things were before.
  * The Pod name must be 42 characters or shorter for this key. A Pod with a longer name logs an error and doesn't write it.
* No client certificate is a setting too: an Ingress with `spec.tls` and no annotations differs from one with `required`.
* Client CAs are compared as loxilb compares them: by the bytes of the bundle, apart from blank space at its start and end. Two Secrets with the same bundle are the same setting. The same certificates with other line ends (CRLF or LF), in another order, or with blank lines between them are another CA.
* Ingresses that need different settings can't be served by the same loxilb-ingress Pods.
* **A new client CA.** loxilb keeps the client CA of port 443 in its certificate store, under the ID `loxilb-ingress-443-client-ca`, and the rules name it. A new CA in the Secret of the Ingress the port follows, or in one that the Ingresses on the port share, replaces the stored CA. The rules stay, so their paths stay served; connections made before keep the CA they were verified with.
  * If another Ingress on the port still has the old CA, it leaves out its HTTPS paths (`ClientCertConflict`), and the HTTPS paths of the Ingresses with the new CA aren't served until its rules are gone. A rule never verifies client certificates against a CA that its Ingress doesn't have.
  * If loxilb doesn't confirm the new CA, every rule that uses it is removed and installed again from the stored CA, and the Ingress gets a `ClientCANotLoaded` Warning event.
* **A new mode or CN check.** The port takes it only when no rule with the old one is left on it. So each Ingress on the port removes its HTTPS rules and installs them again once the others' old rules are gone. Their HTTPS paths aren't served meanwhile, usually for a second or two; an Ingress that waits is tried again at least every 5 seconds.
* A loxilb image whose `GET /netlox/v1/status/capabilities` doesn't list `frontend_client_ca_cert_id` as ready takes the CA in each rule instead. A new CA is then a new setting, like a new mode.

## Inactivity timeout

loxilb closes a connection that has carried no data for the rule's inactivity timeout. The HTTP and HTTPS rules of an Ingress get 1800 seconds (30 minutes), the same default kube-loxilb gives its own rules. Set `loxilb.io/timeout` on the Ingress to change it:

```
metadata:
  annotations:
    loxilb.io/timeout: "7200"   # seconds
```

* Connections that stay open and can be quiet for long, such as a WebSocket behind a web terminal, need a timeout longer than their quiet periods.
* The largest value is 86400 (24 hours); a larger one is lowered to it. A value that isn't a positive number of seconds is ignored, and the default is used.
* kube-loxilb copies the annotations of an HTTPRoute to the Ingress it makes for it, so the annotation can be set on the HTTPRoute.
* Rules of a `loxilb.io/direct-loadbalance-service` Ingress are not affected. They keep loxilb's own default.

**Limitation: the value is per port, not per Ingress.** loxilb (`v0.9.9.2-69-g086576d0`, the current base image) doesn't take the timeout of a connection from the rule that serves it. When it accepts a connection, it takes the timeout of the oldest rule on the port. All HTTP rules of a Pod are on port 80 and all HTTPS rules are on port 443, so:

* The annotation of an Ingress applies to every connection on the port while that Ingress has the oldest rule there. Otherwise it applies to none, also not to the Ingress's own connections.
* Changing the annotation installs the rules of the Ingress again, which makes them the newest on the port. The new value then usually doesn't apply.
* An Ingress with a short timeout and the oldest rule closes the quiet connections of every Ingress on the port.
* The timeout is dependable only when every Ingress on the port has the same value. That is the case when none has the annotation: every connection gets 1800 seconds.

## X-Forwarded-For, X-Forwarded-Proto and X-Forwarded-Host

Set `loxilb.io/forwarded-for: "true"` on an Ingress to have loxilb write these headers on every request of the Ingress's HTTP and HTTPS rules:

```
metadata:
  annotations:
    loxilb.io/forwarded-for: "true"
```

| Header | Value |
|---|---|
| `X-Forwarded-For` | The address the connection comes from, as the loxilb-ingress Pod sees it |
| `X-Forwarded-Proto` | `http` or `https` |
| `X-Forwarded-Host` | The `Host` of the request |

* What the client sent under these names is removed first, so a client can't choose the values. This also drops the values of a proxy in front that adds them.
* The address is the one the Pod sees. If the source address is replaced on the way to the Pod, the header carries that address, not the client's. This happens behind a Service with `externalTrafficPolicy: Cluster`, or behind loxilb in `onearm` mode.
* Any other value, or no annotation, leaves the headers as loxilb handles them by default.
* Changing the annotation installs the rules of the Ingress again, so its paths aren't served for a moment.
* The value belongs to each Ingress's rules, so Ingresses on the same port may differ.
* Rules of a `loxilb.io/direct-loadbalance-service` Ingress don't take it. The Ingress gets a `ForwardedForIgnored` Warning event.
* It needs a loxilb whose `GET /netlox/v1/version` lists `forwarded_for` in `features`. The current base image `v0.9.9.2-69-g086576d0` does. With an older one the rules are installed without the headers, and the Ingress gets a `ForwardedForIgnored` Warning event.
* Pods of this build carry the annotation `loxilb.io/ingress-features: "forwarded-for"`, set in [manifests/loxilb-ingress-deploy.yml](manifests/loxilb-ingress-deploy.yml). kube-loxilb reads it to know that the Pods apply the annotation.

## TLS certificates

loxilb keeps one certificate per host. loxilb-ingress writes the certificate of each `spec.tls` host to `/opt/loxilb/cert/<host>/` and registers it with loxilb.

* **Hosts shared by Ingresses.** Several Ingresses may list the same host under `spec.tls`. The certificate then comes from the oldest of them that lists the host with a `secretName` (by creation time, then namespace and name); the certificate of another is used only while the host has none. It is removed when the last of them is deleted, not when any of them is.
* **Renewal.** When the Secret's certificate or key changes, loxilb-ingress registers the new certificate. loxilb can't replace a registered certificate, so the old one is removed and the new one is registered right after it. Between the two calls, a new connection for the host gets the certificate of the port's listener instead of its own. That is the certificate of the rule the listener was created for, so usually another host's, and a client that verifies the certificate fails the handshake.
* If the new certificate and key don't match, the certificate in use is kept, and the Ingress reports an error until the Secret is fixed.
* **Default certificate.** The DaemonSet mounts the keys `server.crt` and `server.key` of the Secret `loxilb-ssl` at `/opt/loxilb/cert/`. loxilb uses this certificate for the listener of a port when the rule the listener is created for has no certificate of its own. If the Secret has other key names, such as `tls.crt` and `tls.key`, the two paths are empty directories in the Pod and loxilb refuses that rule. A running Pod keeps the files it started with, so to change the default certificate, update the Secret and restart the Pods.

## Wildcard hosts

loxilb-ingress passes the host of an Ingress rule and of `spec.tls` to loxilb as it is written. What a wildcard host such as `*.example.com` matches is therefore decided by loxilb, not by the Ingress specification:

| | `a.example.com` | `a.b.example.com` | `example.com` |
| --- | --- | --- | --- |
| Kubernetes Ingress specification | matches | doesn't match | doesn't match |
| loxilb, routing a request by its host | matches | matches | doesn't match |
| loxilb, selecting a certificate by SNI | matches | doesn't match | doesn't match |

* **Routing.** A wildcard host matches one or more labels (the Gateway API meaning), so an Ingress with `*.example.com` also receives requests for `a.b.example.com`. The paths of an Ingress with the exact host are tried first: a request for `a.example.com` goes to the Ingress with `*.example.com` only when no path of an Ingress with the host `a.example.com` matches it.
* **Certificates.** The certificate of the `spec.tls` host `*.example.com` is served to connections for `a.example.com`, unless `a.example.com` has a certificate of its own. A connection for `a.b.example.com` gets the certificate of the port's listener instead, as a host without a certificate does (see [TLS certificates](#tls-certificates)). Its requests still go to the Ingress with `*.example.com`.
* Wildcard hosts need the base image `loxilb-inference-gateway:v0.9.9.2` or newer. With an older base the rule of a wildcard host is installed, but no request matches it and its certificate is never served.

## Backends in other namespaces

An Ingress refers to Services in its own namespace. To use a Service in another namespace, set `external-backend-service` and name the Service's namespace in `service-<Service name>-namespace`:

```
metadata:
  annotations:
    external-backend-service: "true"
    service-api-namespace: "backends"   # the Service "api" is in the namespace "backends"
```

kube-loxilb sets these on the Ingresses it makes from HTTPRoutes whose backends are in another namespace than the Ingress.
