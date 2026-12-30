# ntopng-exporter

A metric exporter for ntopng which scrapes the API that ntopng exposes and then publishes it as a metric.

This is an example of the types of Grafana dashboards that can be made from these metrics:
![Grafana Example](/docs/grafana_example.png)

## Current State (as of May of 2024)

At this point, I consider ntopng-exporter more or less feature complete. I am continuing to use it personally, and will
continue to update it's dependencies, go versions, etc. on a quarterly basis or so. If there is anything that you find
is broken feel free to open an issue and I'll take a look at it when I get a chance. However, in terms of features, I'm
pretty limited based upon what is available to me from the ntopng API upstream. Unless they change it significantly, it
is unlikely that many features that most people might want are available.

However, if you do find something that is available via the API that I have so far not included here, PR's are always
welcome!

## Contributing

If you'd like to contribute to ntopng-exporter, please see the [Development Guide](docs/development.md) for information
on:

- Setting up your development environment
- Building and testing the project
- Code style guidelines and linting
- Making pull requests

## Installing

Go to the GitHub [Releases Page](https://github.com/aauren/ntopng-exporter/releases) and download a release for your
system. This project publishes binaries for MacOS (darwin), Linux, Windows in x86, amd64, and arm architectures.

## Configuring

ntopng-exporter tries to setup a few sensible defaults for you, but there are some things that it needs to know in order
to run correctly. Specifically, it needs to know the IP and Port of your ntopng setup, what interfaces you want to
monitor on the ntopng machine, and the username/password for ntopng (if you have one set).

By default, your release archive will come with a [sample config file](https://github.com/aauren/ntopng-exporter/blob/main/config/ntopng-exporter.yaml)
that should outline all of the available configuration options as well as point out defaults where they exist.

Modify the default config in any way that you need, and then copy it to one of the following configuration locations
(listed in order of precedence):

- `<user's home directory>/.ntopng-exporter/ntopng-exporter.yaml`
- `/etc/ntopng-exporter/ntopng-exporter.yaml`
- `./config/ntopng-exporter.yaml` (where `./` indicates the working directory that ntopng-exporter is using)

**Note:** `metric.serve.ip` has to be an IP address (IPv4 or IPv6), and `metric.serve.port` has to be between 1 and
65535. Hostnames like `localhost` and a blank `ip` aren't accepted anymore, so ntopng-exporter will refuse to start
with a config that has either of those. Use `127.0.0.1` or `::1` in place of `localhost`, and `0.0.0.0` (the default
when `ip` is left out entirely) to listen on all interfaces.

If you configure authentication options for ntopng-exporter, then your config file will contain sensitive information.
As such, it is recommended that users change the permissions of the config file so that it is not widely readable:

For Linux this would be done with:

```sh
chown <user_ntopng_runs_as> <path_to_config_file>
chmod 700 <path_to_config_file>
```

## Supported Versions of ntopng

Because ntopng's API has shifted quite a bit over the last few versions, this exporter is only able to support version
4.2 and above of ntopng. While I have not specifically tested it against 4.0, I believe that it would not work
correctly. Additionally, I can verify that it does not work at all against version 3.8.X or below.

In ntopng version 5.X they introduced the v2 REST API and deprecated the v1 REST API. While the v2 API appears to be
mostly backwards compatible with the v1 API, it is a different endpoint. After reviewing all of the code changes it
became evident that supporting both versions of the API in a single ntopng-exporter version is not a small task.
Therefore, I am releasing versions of ntopng-exporter that are compatible with either the v1 API or the v2 API and not
both.

For ntopng version 5.X and below, please use ntopng-exporter version `v0.X`

For ntopng version 5.X and above, please use ntopng-exporter version `v1.X`

You'll notice that ntopng version 5.X is compatible with both. For more information please see:
[ntopng release announcment](https://github.com/ntop/ntopng/releases/tag/5.0)

## Running ntopng-exporter

### systemd

If you want to run ntopng-exporter on Linux I recommend copying the [systemd unit file](https://github.com/aauren/ntopng-exporter/blob/main/resources/ntopng-exporter.service)
(also included in your download archive in the `/resources` directory) to your local system and having systemd manage
it so that it starts when your machine starts.

If you do not run ntopng-exporter on the same host that you run ntopng on, you'll want to modify your version of the
unit file and remove: `After=ntopng.service`

To run ntopng-exporter as a service do the following:

```sh
# From your ntopng-exporter unpack directory
sudo cp resources/ntopng-exporter.service /etc/systemd/system
sudo systemctl daemon-reload
sudo systemctl enable ntopng-exporter
sudo systemctl start ntopng-exporter
systemctl status ntopng-exporter
```

If you run it this way, you'll want to put the configuration file in a system wide path like: `/etc/ntopng-exporter`

Currently the exporter just writes all relevant output, including errors, to stdout. If you have any problems with it
starting or it remaining started, be sure to look through the systemd journal for any errors with something like the
following: `journalctl -u ntopng-exporter --since="5m ago"`

#### Root Concerns

If you executed the procedure above, systemd will run ntopng-exporter as root which is absolutely not needed and may
be a security concern. It is recommended to create a separate user for ntopng-exporter and change the systemd file
appropriately.

A basic procedure for this would look like the following:

```sh
sudo useradd -r ntopngexport
sudo chown ntopngexport /etc/ntopng-exporter/ntopng-exporter.yaml
```

The `-r` flag creates the user as a system user which does not have a password, a home directory, or the ability to
login.

Then change the systemd unit file as such:

```service
[Service]
User=ntopngexport
Group=nobody
```

### docker

Another option is to use docker to deploy the service. You can build the docker image yourself, or use one published
on [Docker Hub](https://hub.docker.com).

To run the docker image, a volume containing the `ntopng-exporter.yaml` configuration file named `/config` must be
mounted and the port needs to be exposed, either with a dynamic port allocation with the `--publish-all` option or
with a specific port mapping with `--publish`. An example docker invocation that runs the latest published
ntopng-exporter would look something like this:

```sh
docker run --volume /some/directory/with/config:/config --publish 3001:3001 aauren/ntopng-exporter
```

To build the image yourself, make sure that you have at least docker 17.05 installed, and build using the command
`docker build .` in the checked out repository.

## Running ntopng-exporter Remotely

ntopng-exporter can be run from any machine, it does not have to run on the host that is running ntopng. It only needs
to be able to access the ntopng API endpoint. You can usually check that your API is available using something like
the following curl command:

```sh
curl --cookie "user=admin; password=admin" "http://<ntopng_host>:<ntopng_port>/lua/rest/v1/get/ntopng/interfaces.lua"
```

If that responds, then you should be able to add that endpoint to your .yaml configuration file with confidence.

## Metrics Emitted

Currently, the only supported metric system is Prometheus, however, the design should be extensible to other metric
systems. There are [examples](/docs/ntopng_exporter_example_metrics.md) of the Prometheus metrics emitted in the docs
section of this repo.

Alongside the network metrics, ntopng-exporter emits `ntopng_request_duration_seconds` and
`ntopng_request_errors_total` so that you can see how ntopng itself is holding up. Both are labeled per interface and
per request type, so if one interface's host scrape is what's dragging your scrape cycle out, or if requests are
quietly timing out, you'll be able to see exactly which ones.

### When a Scrape Fails

If ntopng doesn't give us a usable answer for one interface and scrape target, ntopng-exporter keeps publishing the last
good values for it, and everything else carries on as normal. A response that isn't valid JSON counts as a failure
too, because we can't tell how much of it to trust. Retained values are dropped once their last
success is `ntopng.staleAfter` old (three times `scrapeInterval` by default), no matter how many scrapes have failed
since. Set it to `0s` if you'd rather drop data on the first failure. An empty host list from ntopng isn't a failure, it
just clears out the previous hosts.

If a required counter is missing, `null`, or negative for a host or an L7 protocol, we leave that one host or protocol
out, because publishing it would mean making up counter values. Everything else in the response is published as normal,
the scrape still counts as a success, and `ntopng_request_errors_total` goes up by one with a `reason` of `parse`. The
log tells you how many were skipped along with the first error. If nothing in the response is usable, or if it's the
interface data itself that's missing a counter, then we treat the scrape as a failure. Some hosts don't have a `dns`
object, so we skip DNS metrics for those hosts. When `dns` is present, we expect both directions and all their counters.

Each Prometheus scrape reads the network metrics and their health gauges from the same snapshot, even if
ntopng-exporter finishes another scrape in the meantime.

You can keep track of this with the following gauges, which are labeled by `ifname` and `target`:

- `ntopng_scrape_success` - `1` if the last completed scrape worked, `0` if it didn't.
- `ntopng_scrape_last_success_timestamp_seconds` - When the last successful scrape finished, `0` if there hasn't been one.
- `ntopng_scrape_stale` - `1` only while we're serving retained data after a failure.

**Note:** Retained counters don't move, so an outage can look exactly like an interface or host that went quiet. Before
you read anything into a zero rate, be sure to check that the scrapes behind it worked for the entire window, with
something like the following:

```promql
rate(ntopng_host_bytes_sent[5m]) == 0
  and on (instance, ifname)
min_over_time(ntopng_scrape_success{target="hosts"}[5m]) == 1
```

## Grafana Dashboard

There is an example Grafana dashboard that user's can use contained within this repository at [grafana-dashboard.json](/resources/grafana-dashboard.json)

You can also find an example of the dashboard on Grafana's public dashboard service [ntopng-exporter](https://grafana.com/grafana/dashboards/20071)

The dashboard includes a "L7 Application Protocols" row that graphs the `ntopng_l7_*` metrics, breaking down traffic,
flows, and application breed (safe, unsafe, etc.) per protocol so you can see what's actually generating traffic on
an interface.

The dashboard also includes an "Exporter Health" row at the bottom that graphs the `ntopng_request_*` metrics
described above, so you can see request latency and failures per interface and per target without leaving the
dashboard.

## Prometheus Alerts

There is also a set of example Prometheus alerting rules at [prometheus-alerts.yaml](/resources/prometheus-alerts.yaml)
that cover the exporter being down, ntopng being unreachable, requests timing out, scrape cycles overrunning
`scrapeInterval`, ntopng handing back bad responses, and scrapes that keep failing for an interface. The thresholds are
tuned for a small setup, so you'll want to adjust them to match your own `scrapeInterval`, `requestTimeout`, and
`staleAfter` before relying on them. Load them with something like the following in your `prometheus.yml`:

```yaml
rule_files:
  - /etc/prometheus/rules/ntopng-exporter.yaml
```
