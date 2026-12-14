#!/bin/bash

SERVICE_PROC_NAME="service"
LB_PROC_NAME="lb"
AGENT_PROC_NAME="agent"

#set -e

cd ..

pkill -f "$SERVICE_PROC_NAME"

pkill -f "$LB_PROC_NAME"

pkill -f "$AGENT_PROC_NAME"