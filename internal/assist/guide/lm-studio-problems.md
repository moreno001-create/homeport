# LM Studio doesn't answer
Signs: LM Studio, lms, model not found, can't reach 127.0.0.1:1234, local model, no chat model, AI page empty
Applies: any

## Why
LM Studio's model server only runs while it's started: after a restart of the computer, or when LM Studio was closed,
it stays off unless LM Studio is set to run it at login. Or the chosen model was deleted.

## Fix
1. `ai_models_status`: the model server, its models and the one in use.
2. On a Mac server, "Start LM Studio's server" under Check and fix on the Overview page starts it
   (`lms server start`). On another computer, open LM Studio there → Developer → start the server; for use from this
   server it must serve on the local network.
3. So that it's there after a restart: LM Studio's settings → run the LLM server at login.
4. The chosen model is gone: choose another on the AI models page, or download it again in LM Studio.
