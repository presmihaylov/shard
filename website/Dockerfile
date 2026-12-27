# useshards.com. Serves dist/, so run `npm run build` first.
FROM caddy:2.11.9-alpine
# The original binary may bind low ports, which a container without capabilities can't start. A copy drops that.
RUN cp /usr/bin/caddy /usr/local/bin/caddy
COPY Caddyfile /etc/caddy/Caddyfile
COPY dist /srv
USER nobody
EXPOSE 8080
CMD ["/usr/local/bin/caddy", "run", "--config", "/etc/caddy/Caddyfile"]
