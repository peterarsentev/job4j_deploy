FROM node:14.21.3-bullseye-slim AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
RUN npm run build -- --prod --base-href /tracker/

FROM nginx:stable-alpine
COPY docker/tracker-nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist/job4j/ /usr/share/nginx/html/tracker/
EXPOSE 8080
