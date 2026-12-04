# Notehub Outboard Firmware Deployment GitHub Action

A Go-based GitHub Action for deploying [outboard firmware](https://dev.blues.io/notehub/host-firmware-updates/notecard-outboard-firmware-update/#notecard-outboard-firmware-update) updates to devices via the Notehub API. This action uploads the firmware to your Notehub project and triggers an outboard device firmware update (ODFU) on the devices you select.

> [!WARNING]
> This action is experimental and support is not guaranteed at this time. This is subject to change.

## Features

- **Personal Access Token Authentication**: Authenticates with a Notehub personal access token
- **Binary Firmware Upload**: Direct upload of outboard firmware binaries to Notehub
- **Device Targeting**: Multiple targeting options (device UID, tags, serial numbers, fleets, etc.)
- **Safe Targeting**: Fails instead of updating every device when no filter is set, and when no device matches the filters
- **Docker-based**: Lightweight, containerized execution

## Supported Host MCUs

- STM32 ([Swan, Cygnet](https://blues.com/feather-mcu/))
- ESP32
- Any other MCU that supports MCUBoot (e.g. nRF52)

## Setup

### 1. Create a Notehub Personal Access Token

1. Log into your [Notehub](https://notehub.io) account
2. From the user menu in the top-right corner, select **API Access**
3. Click **Create New Token**, limit it to your target project, and choose an expiration date
4. Copy the token

See [Personal Access Tokens](https://dev.blues.io/api-reference/notehub-api/#personal-access-tokens) for details.

### 2. Configure a GitHub Secret

1. Go to your GitHub repository
2. Navigate to **Settings** → **Secrets and variables** → **Actions**
3. Create a repository secret named `NOTEHUB_TOKEN` holding the token

> [!NOTE]
> The `client_id` and `client_secret` inputs still work but are deprecated. Notehub personal access tokens replace OAuth client credentials, and the action uses `token` whenever it is set.

## Usage

### Basic Example

Create a workflow file (e.g., `.github/workflows/deploy-firmware.yml`):

```yaml
name: Deploy Firmware to Notehub

on:
  push:
    tags:
      - 'v*'  # Trigger on version tags

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - name: Checkout code
        uses: actions/checkout@v7

      - name: Build firmware
        run: |
          # Your firmware build steps here, writing build/firmware.bin
          mkdir -p firmware
          cp build/firmware.bin firmware/firmware.bin

      - name: Deploy to Notehub
        uses: blues/notehub-odfu-action@v0.1.0
        with:
          project_uid: 'app:12345678-1234-1234-1234-123456789abc'
          firmware_file: 'firmware.bin'
          token: ${{ secrets.NOTEHUB_TOKEN }}
          tag: 'beta'
```

### Advanced Example with Device Targeting

```yaml
name: Deploy Release to Production Fleet

on:
  release:
    types: [released]

jobs:
  deploy-to-production:
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - name: Download firmware attached to the release
        env:
          GH_TOKEN: ${{ github.token }}
          TAG: ${{ github.event.release.tag_name }}
        run: gh release download "$TAG" --repo "$GITHUB_REPOSITORY" --pattern "app-$TAG.bin" --dir firmware

      - name: Deploy to production devices
        id: deploy
        uses: blues/notehub-odfu-action@v0.1.0
        with:
          project_uid: ${{ vars.NOTEHUB_PROJECT_UID }}
          firmware_file: app-${{ github.event.release.tag_name }}.bin
          token: ${{ secrets.NOTEHUB_TOKEN }}

          # Devices must match every filter
          fleet_uid: ${{ vars.PRODUCTION_FLEET_UID }}
          tag: 'production'
          sku: 'NOTE-WBNAW'

      - name: Report the stored firmware
        env:
          FIRMWARE: ${{ steps.deploy.outputs.firmware_filename }}
        run: echo "Notehub stored the firmware as $FIRMWARE"
```

## Action Inputs

> [!IMPORTANT]
> The action reads firmware from the `firmware/` directory of the workspace, so `firmware_file: 'app.bin'` uploads `firmware/app.bin`. Build or download your binary into `firmware/` first.

### Required Inputs

| Input           | Description                                 | Example                                    |
| --------------- | ------------------------------------------- | ------------------------------------------ |
| `project_uid`   | Notehub Project UID                         | `app:12345678-1234-1234-1234-123456789abc` |
| `firmware_file` | Firmware file path, relative to `firmware/` | `firmware.bin`                             |
| `token`         | Notehub personal access token               | `${{ secrets.NOTEHUB_TOKEN }}`             |

`client_id` and `client_secret` are deprecated alternatives to `token`, used only when `token` is not set.

### Device Targeting

Set at least one filter. A device is updated only if it matches every filter you set. Within one filter, separate several values with commas, e.g. `tag1,tag2`, to match devices that have any of them.

| Input               | Matches devices                                    | Example                      |
| ------------------- | -------------------------------------------------- | ---------------------------- |
| `device_uid`        | With this device UID                               | `dev:12345678`               |
| `tag`               | With this tag                                      | `production`                 |
| `serial_number`     | Whose serial number contains this text             | `SN123456`                   |
| `fleet_uid`         | In this fleet (one fleet only)                     | `fleet:abcdef`               |
| `product_uid`       | Whose Product UID contains this text               | `com.company.product:sensor` |
| `notecard_firmware` | Whose Notecard firmware version contains this text | `8.1.4`                      |
| `location`          | Whose location contains this text                  | `London`                     |
| `sku`               | Whose Notecard SKU contains this text              | `NOTE-WBNAW`                 |

Before uploading, the action lists the devices that match and fails if there are none. To update every device in the project, set `all_devices: true` and no filters.

## Action Outputs

| Output              | Description                                |
| ------------------- | ------------------------------------------ |
| `deployment_status` | `success` or `failure`                     |
| `firmware_filename` | Filename Notehub stored the firmware under |

## Example Workflow

The [build-and-deploy.yml](.github/workflows/build-and-deploy.yml) workflow is an example of how to use this action with the Swan and Cygnet firmware. It builds the firmware using the Arduino CLI, uploads it to Notehub, and triggers an ODFU on the specified devices.
