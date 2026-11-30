*** Settings ***
Documentation       Core DNS smoke tests

Resource            ../../resources/common.resource
Resource            ../../resources/oc.resource
Resource            ../../resources/microshift-network.resource
Resource            ../../resources/dns.resource
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource
Resource            ../../resources/hosts.resource

Suite Setup         Run Keywords
...                     Setup Suite With Namespace
...                     AND    Check CoreDNS Hosts Feature
Suite Teardown      Teardown Suite With Namespace

Test Tags           slow


*** Variables ***
${FAKE_LISTEN_IP}       99.99.99.99
${CUSTOM_HOSTS_FILE}    /tmp/hosts23
${PODS_HOSTS_FILE}      /tmp/hosts/hosts
${HOSTNAME}             ${EMPTY}
${UPDATED_HOSTNAME}     ${EMPTY}
${DNS_TEST_IP_ADDED}    ${False}
${SYNC_FREQUENCY}       ${EMPTY}


*** Test Cases ***
Resolve Host from Default Hosts File
    [Documentation]    Resolve host from default hosts file
    [Setup]    Setup With Hosts File    /etc/hosts
    Resolve Host From Pod    ${HOSTNAME}
    [Teardown]    Teardown Hosts File    /etc/hosts

Resolve Host from Non-Default Hosts File
    [Documentation]    Resolve host from default hosts file
    [Setup]    Setup With Hosts File    ${CUSTOM_HOSTS_FILE}    ${SYNC_FREQUENCY}
    Resolve Host From Pod    ${HOSTNAME}
    [Teardown]    Teardown Hosts File    ${CUSTOM_HOSTS_FILE}

Dynamic Hosts File Update Without Restart
    [Documentation]    Verify hosts file changes are reflected without MicroShift or pod restarts
    [Setup]    Setup With Hosts File    ${CUSTOM_HOSTS_FILE}    ${SYNC_FREQUENCY}
    Resolve Host From Pod    ${HOSTNAME}
    ${UPDATED_HOSTNAME}=    Generate Random HostName
    Add Entry To Hosts    ${FAKE_LISTEN_IP}    ${UPDATED_HOSTNAME}    ${CUSTOM_HOSTS_FILE}
    Resolve Host From Pod    ${UPDATED_HOSTNAME}
    [Teardown]    Teardown Hosts File    ${CUSTOM_HOSTS_FILE}

Disable CoreDNS Hosts And Verify ConfigMap Removed
    [Documentation]    Disable CoreDNS hosts without restarting MicroShift and verify the ConfigMap is removed.
    [Setup]    Set DNS Hosts Status    Enabled
    ${pid}=    MicroShift Process ID
    Oc Get    configmap    openshift-dns    hosts-file
    Set DNS Hosts Status    Disabled
    ${configmap}=    Run With Kubeconfig    oc get configmap hosts-file -n openshift-dns --ignore-not-found -o name
    Should Be Empty    ${configmap}
    ${current_pid}=    MicroShift Process ID
    Should Be Equal    ${current_pid}    ${pid}
    [Teardown]    Restore DNS Hosts Config


*** Keywords ***
Get Config Reload Events
    [Documentation]    List MicroShift configuration reload events by name.
    ${command}=    Catenate
    ...    oc get events.events.k8s.io -n kube-system -o yaml
    ...    --field-selector=reportingController=microshift.openshift.io/config-reload
    ${output}=    Run With Kubeconfig    ${command}    timeout=5s
    ${list}=    Yaml Parse    ${output}
    VAR    ${items}=    ${list}[items]
    ${events}=    Evaluate    {e["metadata"]["name"]: e for e in $items}
    RETURN    ${events}

DNS Reload Events Should Be Emitted
    [Documentation]    Require a new detection and apply event pair for the expected fields.
    [Arguments]    ${previous}    ${expected_fields}
    ${events}=    Get Config Reload Events
    FOR    ${name}    ${event}    IN    &{events}
        IF    $name in $previous or $event["reason"] != "ConfigReloadApplied"
            CONTINUE
        END
        ${fields}=    Evaluate
        ...    set($event["note"].partition("; fields: ")[2].partition("; services: ")[0].split(", "))
        IF    $fields != $expected_fields    CONTINUE
        ${detected}=    Evaluate    $name.removesuffix(".applied") + ".detected"
        IF    $detected in $events and $detected not in $previous and $events[$detected]["reason"] == "ConfigReloadDetected"
            RETURN
        END
    END
    Fail    No matching ConfigReloadDetected and ConfigReloadApplied events for ${expected_fields}

Get DNS Hosts Settings
    [Documentation]    Read the on-disk settings to distinguish an effective change from a no-op.
    ${config}=    Show Config    effective
    VAR    ${hosts}=    ${config}[dns][hosts]
    ${frequency}=    Evaluate    ($config.get("kubelet") or {}).get("syncFrequency")
    VAR    &{settings}=
    ...    dns.hosts.status=${hosts}[status]
    ...    dns.hosts.file=${hosts}[file]
    ...    kubelet=${frequency}
    RETURN    ${settings}

Change DNS Test Drop In
    [Documentation]    Change or remove one test drop-in and wait for its effective changes to be applied.
    [Arguments]    ${kind}    ${content}=${None}
    VAR    ${name}=    99-${NAMESPACE}-dns-${kind}
    TRY
        ${before}=    Get DNS Hosts Settings
        ${previous}=    Get Config Reload Events
        IF    $content is not None
            Drop In MicroShift Config    ${content}    ${name}
        END
    FINALLY
        IF    $content is None
            Remove Drop In MicroShift Config    ${name}
            Verify Remote File Does Not Exist With Sudo    /etc/microshift/config.d/${name}.yaml
        END
    END
    ${after}=    Get DNS Hosts Settings
    ${fields}=    Evaluate    {field for field, _ in ($before.items() - $after.items())}
    IF    $fields
        Wait Until Keyword Succeeds    90s    1s    DNS Reload Events Should Be Emitted    ${previous}    ${fields}
    END
    RETURN    ${after}

Set DNS Hosts Status
    [Documentation]    Toggle hosts support without changing the configured file.
    [Arguments]    ${status}
    ${config}=    Catenate    SEPARATOR=\n
    ...    dns:
    ...    \ \ hosts:
    ...    \ \ \ status: ${status}
    ${settings}=    Change DNS Test Drop In    status    ${config}
    Should Be Equal    ${settings}[dns.hosts.status]    ${status}

Set DNS Hosts File
    [Documentation]    Switch the hosts file while hosts support is enabled, optionally speeding up volume sync.
    [Arguments]    ${hostsfile}    ${frequency}
    ${config}=    Catenate    SEPARATOR=\n
    ...    dns:
    ...    \ \ hosts:
    ...    \ \ \ file: ${hostsfile}
    IF    $frequency
        ${config}=    Catenate    SEPARATOR=\n
        ...    ${config}
        ...    kubelet:
        ...    \ \ syncFrequency: ${frequency}
    END
    ${settings}=    Change DNS Test Drop In    file    ${config}
    Should Be Equal    ${settings}[dns.hosts.file]    ${hostsfile}
    IF    $frequency    Should Be Equal    ${settings}[kubelet]    ${frequency}

Setup With Hosts File
    [Documentation]    Live-reload the hosts config and wait for a CoreDNS pod with the hosts volume to be ready.
    [Arguments]    ${hostsfile}    ${frequency}=${EMPTY}
    Add Fake IP To NIC    ${FAKE_LISTEN_IP}
    VAR    ${DNS_TEST_IP_ADDED}=    ${True}    scope=TEST
    ${hostname}=    Generate Random HostName
    VAR    ${HOSTNAME}=    ${hostname}    scope=TEST
    Add Entry To Hosts    ${FAKE_LISTEN_IP}    ${HOSTNAME}    ${hostsfile}
    Set DNS Hosts Status    Enabled
    Set DNS Hosts File    ${hostsfile}    ${frequency}
    Wait Until Keyword Succeeds    90s    1s    CoreDNS Pod With Hosts Volume Should Be Ready

CoreDNS Pod With Hosts Volume Should Be Ready
    [Documentation]    Do not count the old serving pod during a surge rollout if it lacks the hosts volume.
    ${output}=    Run With Kubeconfig
    ...    oc get pods -n openshift-dns -l dns.operator.openshift.io/daemonset-dns=default -o yaml
    ...    timeout=5s
    ${list}=    Yaml Parse    ${output}
    FOR    ${pod}    IN    @{list}[items]
        IF    $pod["metadata"].get("deletionTimestamp")    CONTINUE
        ${hosts}=    Evaluate
        ...    any(v.get("configMap", {}).get("name") == "hosts-file" for v in $pod["spec"].get("volumes", []))
        ${ready}=    Evaluate
        ...    any(c["type"] == "Ready" and c["status"] == "True" for c in $pod.get("status", {}).get("conditions", []))
        IF    $hosts and $ready    RETURN
    END
    Fail    No ready CoreDNS pod has the hosts-file ConfigMap volume

Restore DNS Hosts Config
    [Documentation]    Restore the original file before restoring the original hosts status.
    TRY
        Change DNS Test Drop In    file
    FINALLY
        Change DNS Test Drop In    status
    END

Teardown Hosts File
    [Documentation]    Restore DNS config and remove entries from the file they were added to.
    [Arguments]    ${hostsfile}
    Run Keywords
    ...    Restore DNS Hosts Config
    ...    AND    Remove DNS Test Host Entries    ${hostsfile}
    ...    AND    Run Keyword If    ${DNS_TEST_IP_ADDED}    Remove Fake IP From NIC    ${FAKE_LISTEN_IP}

Remove DNS Test Host Entries
    [Documentation]    Remove only entries generated by this test, even if its first lookup failed.
    [Arguments]    ${hostsfile}
    FOR    ${name}    IN    ${HOSTNAME}    ${UPDATED_HOSTNAME}
        IF    $name    Remove Entry From Hosts    ${name}    ${hostsfile}
    END

Check CoreDNS Hosts Feature
    [Documentation]    Skip suite if CoreDNS hosts feature is not available
    ${config}=    Show Config    default
    TRY
        VAR    ${hosts}=    ${config}[dns][hosts]
    EXCEPT
        Skip    CoreDNS hosts feature not available in this MicroShift version
    END
