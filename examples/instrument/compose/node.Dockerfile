# Image for the uninstrumented Vercel AI SDK sample: ../ts-vercel-ai-sdk/app plus runner.mjs.
# Build context: examples/instrument.
FROM node:22-slim
WORKDIR /app
COPY ts-vercel-ai-sdk/package.json ts-vercel-ai-sdk/package-lock.json /app/
RUN npm ci --no-audit --no-fund --silent
COPY ts-vercel-ai-sdk/app/ /app/app/
COPY compose/runner.mjs /app/runner.mjs
EXPOSE 8000
CMD ["node", "--import", "tsx", "/app/runner.mjs"]
