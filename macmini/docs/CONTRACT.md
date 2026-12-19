# What Macs still lack

htc-zygote runs a release's process components as launchd jobs, and its policy names the programs and directories they may use; [docs/zygote.md](../../docs/zygote.md#macos) describes both. The fleet service takes a host's platform and serial number, and approved keys. Still missing:

## The fleet service

- It does not offer a host a release that does not run on its `Machine.Platform`, and refuses to assign a profile with such a release. An empty platform is Linux. Until then a Mac refuses a release for Linux itself, and reports why.
- Its pages show a process component's `program` where they show a container's image.
- It serves the package, and "Add a machine" has a choice for macOS.

## htc-zygote

**Unattended enrollment:** a setting with which htc-zygote asks by itself at the first start, and asks again when a request expires, at growing intervals up to an hour.

## Jamf

The extension attribute that reports the thumbprint:

```
#!/bin/sh
echo "<result>$(/usr/local/bin/htc-zygote key | sed -n 's/^Thumbprint: *//p')</result>"
```

The Jamf client needs the privileges to read computers and computer groups and no others. An administrator of one lab Mac can report a thumbprint of their choice for that Mac, and so enroll one other machine in its place. Jamf's record of the Mac shows the change.
