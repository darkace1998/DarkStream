# Docker Setup for DarkStream

This guide explains how to build and run the DarkStream distributed video converter using Docker and Docker Compose.

Current behavior: the master performs an initial scan on startup, and periodic rescans only run when `scanner.scan_interval` is set (set it to `0` to disable). Workers also start a loopback diagnostics server and log the exact `/healthz` and `/metrics` URLs.

## Quick Start

### Using Docker Compose (Recommended)

```bash
# Build and start all services
docker-compose up -d

# View logs
docker-compose logs -f

# Check service status
docker-compose ps

# Stop services
docker-compose down

# Stop and remove volumes
docker-compose down -v
```

### All-in-one (single container)

The `all-in-one` service runs master and worker in one container. It uses the
same port and database as the services above, so run one or the other:

```bash
docker-compose up -d all-in-one
```

With `DARKSTREAM_API_KEY` set, the master also needs TLS: mount a certificate
valid for `localhost` and set `DARKSTREAM_TLS_CERT` and `DARKSTREAM_TLS_KEY`.

### Verify Services Are Running

```bash
# Check master liveness
curl http://localhost:8080/healthz

# Check master readiness
curl http://localhost:8080/readyz

# Check detailed health status
curl http://localhost:8080/api/health

# View metrics
curl http://localhost:8080/metrics

# View master logs
docker-compose logs master

# View worker logs
docker-compose logs worker1

# Execute CLI commands inside the container
docker-compose exec cli ./video-converter-cli status --master-url http://master:8080
```

Worker diagnostics bind to `127.0.0.1` on an ephemeral port; check the worker startup logs for the exact URLs.

## Building Individual Services

### Build Only Master
```bash
docker build --target master -t darkstream:master .
```

### Build Only Worker
```bash
docker build --target worker -t darkstream:worker .
```

### Build Only CLI
```bash
docker build --target cli -t darkstream:cli .
```

### Build All-in-One Development Image
```bash
docker build --target all-in-one -t darkstream:all-in-one .
```

## Running Individual Services

### Run Master Service
```bash
docker run -d \
  --name darkstream-master \
  -p 8080:8080 \
  -v videos:/mnt/storage/videos \
  -v converted:/mnt/storage/converted \
  -v master_db:/app/db \
  darkstream:master
```

### Run Worker Service
```bash
docker run -d \
  --name darkstream-worker-1 \
  -v worker_tmp:/tmp/converter-cache \
  --link darkstream-master:master \
  darkstream:worker -url http://master:8080 -id worker-1
```

### Run CLI Tool
```bash
docker run --rm -it \
  -v videos:/mnt/storage/videos \
  --link darkstream-master:master \
  darkstream:cli status --master-url http://master:8080
```

## GPU Support

### NVIDIA GPU Setup

The worker image is based on `ubuntu:24.04` with FFmpeg and the Vulkan loader
(`libvulkan1`, `mesa-vulkan-drivers`). The NVIDIA libraries come from the host:
the NVIDIA container runtime mounts those selected by
`NVIDIA_DRIVER_CAPABILITIES`.

### Requirements

1. **NVIDIA GPU** with compute capability
2. **NVIDIA Docker Runtime** installed on your host:

```bash
# Install NVIDIA Docker runtime (Ubuntu)
curl https://get.docker.com | sh
sudo apt-get install -y nvidia-docker2
sudo systemctl restart docker

# Verify installation
docker run --rm --gpus all ubuntu nvidia-smi
```

3. **NVIDIA Drivers** installed on host system

### Using GPU with Docker Compose

GPU support is **enabled by default** in docker-compose.yml. Just run:

```bash
# Build and start with GPU support
docker-compose up -d

# Verify GPU is available in workers
docker-compose exec worker1 nvidia-smi
```

### Running Worker with GPU Only

```bash
docker run --gpus all -d \
  --name darkstream-worker-1 \
  -e NVIDIA_VISIBLE_DEVICES=all \
  -e NVIDIA_DRIVER_CAPABILITIES=compute,utility,video,graphics \
  -v worker_tmp:/tmp/converter-cache \
  --network darkstream \
  darkstream:worker -url http://master:8080 -id worker-1
```

### GPU Environment Variables

The following environment variables are set for GPU support:

```dockerfile
NVIDIA_VISIBLE_DEVICES=all                                 # Expose all GPUs
NVIDIA_DRIVER_CAPABILITIES=compute,utility,video,graphics  # video: NVENC/NVDEC, graphics: Vulkan
```

### Testing GPU Access

```bash
# Check GPU availability in worker
docker-compose exec worker1 nvidia-smi

# Check the NVENC and CUDA libraries
docker-compose exec worker1 ldconfig -p | grep -E "nvidia-encode|cuda"
```

### Troubleshooting GPU Issues

**GPU not visible in container:**
```bash
# Check NVIDIA Docker runtime
docker run --rm --gpus all ubuntu nvidia-smi

# If not found, reinstall nvidia-docker
sudo apt-get install --reinstall nvidia-docker2
sudo systemctl restart docker
```

**Out of GPU memory:**
- Check current GPU usage: `docker-compose exec worker1 nvidia-smi`
- Reduce concurrent workers or video resolution
- Monitor with: `watch -n 1 docker-compose exec worker1 nvidia-smi`

**Performance issues:**
- Ensure compute capability ≥ 3.5
- Check nvidia-docker version: `nvidia-docker version`
- Verify driver compatibility: `nvidia-smi`

## Configuration

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `DARKSTREAM_API_KEY` | _(unset)_ | API key of the master (requires TLS), and the one workers and the CLI use to connect |
| `DARKSTREAM_WORKER_TOKEN` | _(unset)_ | Token of a single worker, used instead of the API key |
| `DARKSTREAM_TLS_CERT`, `DARKSTREAM_TLS_KEY` | _(unset)_ | Certificate and key files of the master |
| `DARKSTREAM_SERVER_HOST`, `DARKSTREAM_SERVER_PORT` | config file | Listen address of the master |
| `DARKSTREAM_LOG_LEVEL`, `DARKSTREAM_LOG_FORMAT` | config file | Logging of the master (also `LOG_LEVEL`, `LOG_FORMAT`) |

Workers take their logging settings from their config file or the master. Point them
at the master with `-url http://master:8080` (remote configuration mode) or
`worker.master_url` in a mounted worker config.

### Config Files

Edit the YAML configuration files and mount them as volumes:

The master scanner supports periodic rescans via `scanner.scan_interval`; set it to `0` to keep startup-only discovery.

```bash
# Copy example configs to customize them
cp video-converter-master/config.yaml.example config-master.yaml
cp video-converter-worker/config.yaml.example config-worker.yaml

# Edit configurations
nano config-master.yaml
nano config-worker.yaml

# Update docker-compose.yml volumes section to use your custom configs
```

## Docker Network

Services communicate via the `darkstream` bridge network:
- **Master**: Available at `http://master:8080` from worker containers
- **Workers**: Register with master automatically
- **CLI**: Can reach master at `http://master:8080`

## Volumes

| Volume | Purpose |
|--------|---------|
| `videos_storage` | Shared video storage for all services |
| `master_db` | Master service database persistence |
| `worker1_tmp` | Worker 1 temporary work directory |
| `worker2_tmp` | Worker 2 temporary work directory |

## Troubleshooting

### Check service health endpoints
```bash
curl http://localhost:8080/healthz
curl http://localhost:8080/readyz
curl http://localhost:8080/api/health
docker-compose logs -f master
docker-compose logs -f worker1
```

### Test connectivity between services
```bash
docker-compose exec master curl http://master:8080/healthz
```

### Rebuild services
```bash
docker-compose build --no-cache
docker-compose up -d
```

### Clean up everything
```bash
docker-compose down -v
docker system prune -a
```

## Performance Tips

1. **Use named volumes** for persistent data (already configured)
2. **Enable BuildKit** for faster builds: `export DOCKER_BUILDKIT=1`
3. **Use `.dockerignore`** to exclude unnecessary files
4. **Pin Go version** to ensure consistency
5. **Multi-stage builds** reduce final image size

## Production Deployment

For production, consider:

1. **Use private Docker registry** instead of public
2. **Add health checks** (already included in docker-compose.yml)
3. **Use proper secrets management** (docker secrets, external vault)
4. **Enable restart policies** (already set to `unless-stopped`)
5. **Monitor resource limits** in docker-compose.yml
6. **Use proper logging drivers** (e.g., splunk, awslogs)
7. **Implement scaling** with orchestration tools (Kubernetes, Docker Swarm)

Example production deployment with resource limits:

```yaml
services:
  master:
    # ... other config ...
    deploy:
      resources:
        limits:
          cpus: '2'
          memory: 2G
        reservations:
          cpus: '1'
          memory: 1G
```

## Additional Resources

- [Docker Documentation](https://docs.docker.com/)
- [Docker Compose Documentation](https://docs.docker.com/compose/)
- [NVIDIA Docker Documentation](https://github.com/NVIDIA/nvidia-docker)
- [FFmpeg Documentation](https://ffmpeg.org/documentation.html)
- [Vulkan Documentation](https://www.khronos.org/vulkan/)
