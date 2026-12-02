*** Settings ***
Documentation       Tests for audit log profile configuration and log file rotation

Resource            ../../resources/common.resource
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-host.resource
Resource            ../../resources/microshift-process.resource
Resource            ../../resources/oc.resource

Suite Setup         Setup
Suite Teardown      Teardown

Test Tags           slow


*** Variables ***
${AUDIT_LOG}            /var/log/kube-apiserver/audit.log
${AUDIT_LOG_DIR}        /var/log/kube-apiserver
${TEST_NS}              audit-test-ns

${PROFILE_NONE}         SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ profile: None

${PROFILE_DEFAULT}      SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ profile: Default

${PROFILE_WRITE}        SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ profile: WriteRequestBodies

${PROFILE_ALL}          SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ profile: AllRequestBodies

${PROFILE_INVALID}      SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ profile: Unknown

${ROTATION_CONFIG}      SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ maxFileSize: 2
...                     \ \ \ \ maxFiles: 2
...                     \ \ \ \ profile: AllRequestBodies

${ROTATION_INVALID}     SEPARATOR=\n
...                     apiServer:
...                     \ \ auditLog:
...                     \ \ \ \ maxFileSize: invalid
...                     \ \ \ \ profile: Default


*** Test Cases ***
Invalid Audit Profile Is Rejected Live
    [Documentation]    An unrecognized audit profile should be rejected without stopping MicroShift.
    VAR    ${audit_drop_in}=    ${TRUE}    scope=TEST
    ${event}    ${events}=    Drop In MicroShift Config Hot Reload    ${PROFILE_INVALID}    10-audit
    ...    outcome=Rejected
    Should Contain    ${event}[note]    invalid value for apiserver.auditlog.profile
    Run With Kubeconfig    oc get namespace ${TEST_NS}

    [Teardown]    Restore Audit Config

Invalid Audit Rotation Values Are Rejected Live
    [Documentation]    Non-integer rotation parameters should be rejected without stopping MicroShift.
    VAR    ${audit_drop_in}=    ${TRUE}    scope=TEST
    ${event}    ${events}=    Drop In MicroShift Config Hot Reload    ${ROTATION_INVALID}    10-audit
    ...    outcome=Rejected
    Should Contain    ${event}[note]    candidate failed loading or validation
    Run With Kubeconfig    oc get namespace ${TEST_NS}

    [Teardown]    Restore Audit Config

Audit Profile None Produces No Logs
    [Documentation]    With profile None, no audit entries should be written.
    Apply Audit Config    ${PROFILE_NONE}

    ${cm_name}=    New Audit Configmap Name    none
    Oc Create    configmap ${cm_name} -n ${TEST_NS}

    ${count}=    Grep Audit Log Count    ${cm_name}
    Should Be Equal As Integers    ${count}    0

    [Teardown]    Clean Up Audit Configmap Test

Audit Profile Default Logs Metadata Only
    [Documentation]    Default profile should log metadata but not request/response bodies.
    Apply Audit Config    ${PROFILE_DEFAULT}

    ${cm_name}=    New Audit Configmap Name    default
    Oc Create    configmap ${cm_name} -n ${TEST_NS}
    Oc Get    configmap    ${TEST_NS}    ${cm_name}

    ${meta_count}=    Grep Audit Log Count    ${cm_name}
    Should Be True    ${meta_count} > 0

    ${body_count}=    Grep Audit Log Bodies Count    ${cm_name}
    Should Be Equal As Integers    ${body_count}    0

    [Teardown]    Clean Up Audit Configmap Test

Unchanged Managed Workloads Are Not Rewritten On Restart
    [Documentation]    A warm restart should read managed Deployments and DaemonSets without rewriting them.
    Apply Audit Config    ${PROFILE_DEFAULT}
    ${since}=    Command Should Work    date -u +%Y-%m-%dT%H:%M:%S.%6NZ
    Restart MicroShift

    Apps Agent Should Only Read Workload    ${since}    deployments    openshift-service-ca    service-ca
    Apps Agent Should Only Read Workload    ${since}    daemonsets    openshift-dns    dns-default

    [Teardown]    Restore Audit Config

Audit Profile WriteRequestBodies Logs Write Operations
    [Documentation]    WriteRequestBodies should log request bodies for write operations
    ...    (create, update, patch, delete) but not for read operations.
    Apply Audit Config    ${PROFILE_WRITE}

    ${cm_name}=    New Audit Configmap Name    write
    Oc Create    configmap ${cm_name} -n ${TEST_NS}
    Oc Get    configmap    ${TEST_NS}    ${cm_name}

    ${write_bodies}=    Grep Audit Log Write Bodies    ${cm_name}
    Should Be True    ${write_bodies} > 0

    ${read_bodies}=    Grep Audit Log Read Bodies    ${cm_name}
    Should Be Equal As Integers    ${read_bodies}    0

    [Teardown]    Clean Up Audit Configmap Test

Audit Profile AllRequestBodies Logs All Operations
    [Documentation]    AllRequestBodies should log request bodies for all operations.
    Apply Audit Config    ${PROFILE_ALL}

    ${cm_name}=    New Audit Configmap Name    all
    Oc Create    configmap ${cm_name} -n ${TEST_NS}
    Oc Get    configmap    ${TEST_NS}    ${cm_name}

    ${write_bodies}=    Grep Audit Log Write Bodies    ${cm_name}
    Should Be True    ${write_bodies} > 0

    ${read_bodies}=    Grep Audit Log Read Bodies    ${cm_name}
    Should Be True    ${read_bodies} > 0

    [Teardown]    Clean Up Audit Configmap Test

Audit Log File Exists With Correct Permissions
    [Documentation]    Verify the audit log file exists at the expected path with correct
    ...    file permissions and root:root ownership.
    ${output}=    Command Should Work    ls -l ${AUDIT_LOG}
    Should Match Regexp    ${output}    ^-rw
    Should Match Regexp    ${output}    root\\s+root

Audit Log Rotation Respects Max File Size And Count
    [Documentation]    With maxFileSize=2 (MB) and maxFiles=2, audit log rotation should
    ...    produce exactly 2 backup files of approximately 2MB each.
    ${backups}=    List Audit Backups
    Apply Audit Config    ${ROTATION_CONFIG}

    Wait Until Keyword Succeeds    60x    5s
    ...    Audit Backup Files Should Match    2    ${backups}

    [Teardown]    Restore Audit Config


*** Keywords ***
Apps Agent Should Only Read Workload
    [Documentation]    Check the startup asset applier read this workload and made no write requests.
    [Arguments]    ${since}    ${kind}    ${namespace}    ${name}
    ${filter}=    Catenate
    ...    select(.stage == "ResponseComplete" and .requestReceivedTimestamp >= $since)
    ...    | select(.objectRef.resource == $kind and .objectRef.namespace == $namespace
    ...    and .objectRef.name == $name and (.userAgent | endswith("/apps-agent")))
    ...    | .verb
    ${command}=    Catenate
    ...    jq -r --arg since '${since}' --arg kind '${kind}' --arg namespace '${namespace}'
    ...    --arg name '${name}' '${filter}' ${AUDIT_LOG}
    ${verbs}=    Command Should Work    ${command}
    Should Be Equal As Strings    ${verbs}    get

Setup
    [Documentation]    Test suite setup
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig
    Command Should Work    test ! -e /etc/microshift/config.d/10-audit.yaml
    ${config}=    Show Config    effective
    VAR    ${audit_baseline}=    ${config}[apiServer][auditLog]    scope=SUITE
    Oc Delete    namespace ${TEST_NS} --ignore-not-found
    Oc Create    namespace ${TEST_NS}

Teardown
    [Documentation]    Clean up the test namespace and connection.
    Oc Delete    namespace ${TEST_NS} --ignore-not-found
    Remove Kubeconfig
    Logout MicroShift Host

Apply Audit Config
    [Documentation]    Apply only when the test config differs from the original audit settings.
    [Arguments]    ${config}
    ${parsed}=    Yaml Parse    ${config}
    VAR    ${audit}=    ${parsed}[apiServer][auditLog]
    ${fields}=    Evaluate
    ...    sorted("apiServer.auditLog." + key for key, value in ($audit.items() - $audit_baseline.items()))
    IF    not $fields    RETURN
    VAR    ${audit_drop_in}=    ${TRUE}    scope=TEST
    Drop In MicroShift Config Hot Reload    ${config}    10-audit    @{fields}
    VAR    @{audit_reload_fields}=    @{fields}    scope=TEST

Restore Audit Config
    [Documentation]    Restore applied settings, or just remove an attempted or rejected drop-in.
    ${attempted}=    Get Variable Value    \${audit_drop_in}    ${FALSE}
    IF    not $attempted    RETURN
    ${fields}=    Get Variable Value    \${audit_reload_fields}    ${EMPTY}
    IF    $fields
        Remove MicroShift Config Drop In Live    10-audit    @{fields}
    ELSE
        Remove Drop In MicroShift Config    10-audit
    END

New Audit Configmap Name
    [Documentation]    Use a fresh resource name so old audit entries cannot satisfy an assertion.
    [Arguments]    ${profile}
    ${suffix}=    Evaluate    uuid.uuid4().hex    modules=uuid
    VAR    ${audit_cm_name}=    audit-${profile}-${suffix}    scope=TEST
    RETURN    ${audit_cm_name}

Clean Up Audit Configmap Test
    [Documentation]    Restore the audit config even if deleting the test resource fails.
    ${name}=    Get Variable Value    \${audit_cm_name}    ${EMPTY}
    TRY
        IF    $name    Oc Delete    configmap ${name} -n ${TEST_NS} --ignore-not-found
    FINALLY
        Restore Audit Config
    END

Grep Audit Log Count
    [Documentation]    Count audit log entries matching the resource name
    [Arguments]    ${resource_name}
    ${stdout}=    Command Should Work
    ...    grep -c '"${resource_name}"' ${AUDIT_LOG} || test $? -eq 1
    RETURN    ${stdout.strip()}

Grep Audit Log Bodies Count
    [Documentation]    Count audit entries with requestObject or responseObject for a resource
    [Arguments]    ${resource_name}
    ${stdout}=    Command Should Work
    ...    grep '"${resource_name}"' ${AUDIT_LOG} | grep -c '"requestObject"\\|"responseObject"' || test $? -eq 1
    RETURN    ${stdout.strip()}

Grep Audit Log Write Bodies
    [Documentation]    Count audit entries with requestObject for write verbs
    [Arguments]    ${resource_name}
    ${stdout}=    Command Should Work
    ...    grep '"${resource_name}"' ${AUDIT_LOG} | grep -E '"verb":"(create|update|patch|delete)"' | grep -c '"requestObject"' || test $? -eq 1
    RETURN    ${stdout.strip()}

Grep Audit Log Read Bodies
    [Documentation]    Count audit entries with responseObject for read verbs
    [Arguments]    ${resource_name}
    ${stdout}=    Command Should Work
    ...    grep '"${resource_name}"' ${AUDIT_LOG} | grep -E '"verb":"(get|list|watch)"' | grep -c '"responseObject"' || test $? -eq 1
    RETURN    ${stdout.strip()}

List Audit Backups
    [Documentation]    List the current rotated audit log files.
    ${output}=    Command Should Work    find ${AUDIT_LOG_DIR} -name 'audit-*.log' -type f
    RETURN    ${output.splitlines()}

Audit Backup Files Should Match
    [Documentation]    Verify the expected number of audit backup files exist and each is at least 1MB.
    ...    Generates API traffic to fill audit logs while waiting.
    [Arguments]    ${expected_count}    ${old_backups}
    Generate API Traffic
    ${backups}=    List Audit Backups
    Length Should Be    ${backups}    ${expected_count}
    FOR    ${backup}    IN    @{backups}
        Should Not Contain    ${old_backups}    ${backup}    Backup predates this test: ${backup}
    END
    ${size_count}=    Command Should Work
    ...    find ${AUDIT_LOG_DIR} -name 'audit-*.log' -type f -size +1M | wc -l
    Should Be Equal As Integers    ${size_count.strip()}    ${expected_count}
    ...    Rotated audit files should each be at least 1MB

Generate API Traffic
    [Documentation]    Generate API activity to produce audit log entries.
    ...    Fails if none of the API operations succeed.
    VAR    ${successes}=    ${0}
    FOR    ${i}    IN RANGE    20
        Run With Kubeconfig    oc get pods -A    allow_fail=True
        ${stdout}    ${rc}=    Run With Kubeconfig
        ...    oc create configmap traffic-cm-${i} -n ${TEST_NS} --from-literal=data=${{"x" * 4096}}
        ...    allow_fail=True    return_rc=True
        IF    ${rc} == 0
            ${successes}=    Evaluate    ${successes} + 1
        END
        Run With Kubeconfig    oc delete configmap traffic-cm-${i} -n ${TEST_NS} --ignore-not-found    allow_fail=True
    END
    Should Be True    ${successes} > 0    No API traffic was generated — API server may be down
