# Every Kubernetes x Valkey cell of hack/e2e-compat.json, as the CI matrix of
# test-e2e-compat.yml. $k8s and $valkey are space-separated minors to keep;
# empty keeps all of them.

def pick($want):
  ($want | split(" ") | map(select(. != ""))) as $w
  | map(select(($w | length) == 0 or (.minor | IN($w[]))));

.kindSha256 as $sha
| [ (.kubernetes | pick($k8s))[] as $k
    | (.valkey | pick($valkey))[] as $v
    | {k8s: $k.minor, nodeImage: $k.image, kind: $k.kind, kindSha256: $sha[$k.kind],
       valkey: $v.minor, valkeyImage: $v.image} ]
| if length == 0 then error("no cells match k8s=\"\($k8s)\" valkey=\"\($valkey)\"") else . end
