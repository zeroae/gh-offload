# The command starts its own container, publishes a port and mounts the checkout.
set -e
mkdir -p site; echo "hello $1" > site/index.html
docker run -d --name web -p 8080:80 -v "$PWD/site:/usr/share/nginx/html:ro" public.ecr.aws/docker/library/nginx:alpine >/dev/null
for _ in $(seq 20); do curl -fs localhost:8080 && break; sleep 0.5; done
docker rm -f web >/dev/null
