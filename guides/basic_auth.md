### <u> Basic Authentication </u>

> **Breaking change notice**
>
> The Cloud Connector instance URL must use HTTPS for all authentication methods, whether configured through `instance_url` or `SCC_INSTANCE_URL`.
> Basic Auth sends credentials as a base64-encoded header — transmitting them over a plain HTTP connection exposes them in clear text on the network.
>
> **To fix:** change any HTTP instance URL to the Cloud Connector's HTTPS endpoint.
> For a self-signed certificate, configure `ca_certificate` with the trusted server CA certificate.
> Certificate-based authentication also requires HTTPS. `skip_ssl_validation` does not permit HTTP connections.

You would require a valid **username** and **password** of an [Administrator](https://help.sap.com/docs/connectivity/sap-btp-connectivity-cf/cloud-connector-initial-configuration#loiodb9170a7d97610148537d5a84bf79ba2__log_in) to get authenticated.
 
There are multiple ways to configure your credentials.

1. You can configure them as part of the provider configuration as shown below:

    ```terraform
    provider "scc" {
        instance_url = <your_instance_url>
        username = <your_username>
        password = <your_password>
    }
    ```

2. You can export them as environment variables as shown below:

    #### Windows 

    If you use Windows CMD, do the export via the following commands:

    ```Shell
    set SCC_USERNAME=<your_username>
    set SCC_PASSWORD=<your_password>
    ```

    If you use Powershell, do the export via the following commands:

    ```Shell
    $Env:SCC_USERNAME = '<your_username>'
    $Env:SCC_PASSWORD = '<your_password>'
    ```

    #### Mac

    For Mac OS export the environment variables via:

    ```Shell
    export SCC_USERNAME=<your_username>
    export SCC_PASSWORD=<your_password>
    ```

    #### Linux

    For Linux export the environment variables via:

    ```Shell
    export SCC_USERNAME=<your_username>
    export SCC_PASSWORD=<your_password>
    ```