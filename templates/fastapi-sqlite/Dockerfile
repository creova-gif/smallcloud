FROM python:3.12-slim AS base
WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    SMALLCLOUD_SQLITE_PATH=/data/app.db

RUN pip install --no-cache-dir fastapi==0.115.0 uvicorn==0.30.6 pydantic==2.9.2 \
    && groupadd --system smallcloud \
    && useradd --system --gid smallcloud --no-create-home smallcloud \
    && mkdir -p /data \
    && chown -R smallcloud:smallcloud /data /app

COPY --chown=smallcloud:smallcloud app.py /app/app.py
USER smallcloud
# The daemon publishes each app on a dynamically allocated host port and
# injects PORT=<that port>; the container must listen on the same port.
EXPOSE 8000
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD ["python", "-c", "import os,urllib.request; urllib.request.urlopen('http://127.0.0.1:'+os.environ.get('PORT','8000')+'/healthz')"]
CMD ["python", "-c", "import os,uvicorn; uvicorn.run('app:app', host='0.0.0.0', port=int(os.environ.get('PORT','8000')))"]
