FROM node:24-alpine AS build
WORKDIR /site
COPY docs/package.json docs/package-lock.json ./docs/
RUN npm ci --prefix docs
COPY . .
RUN npm run build --prefix docs && node build.mjs && node --test site.test.mjs

FROM caddy:2-alpine
COPY Caddyfile /etc/caddy/Caddyfile
COPY --from=build /site/dist /srv
