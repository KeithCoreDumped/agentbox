# Agentbox: /etc/profile resets PATH for login shells. Restore the tool layer
# first, and append the host CUDA Toolkit that GPU workspaces mount read-only.
case ":${PATH}:" in
  *:/run/agentbox/tools/bin:*) ;;
  *) PATH="/run/agentbox/tools/bin${PATH:+:${PATH}}" ;;
esac
if [ -d /usr/local/cuda/bin ]; then
  case ":${PATH}:" in
    *:/usr/local/cuda/bin:*) ;;
    *) PATH="${PATH:+${PATH}:}/usr/local/cuda/bin" ;;
  esac
  if [ -z "${CUDA_HOME:-}" ]; then
    CUDA_HOME=/usr/local/cuda
    export CUDA_HOME
  fi
fi
export PATH
