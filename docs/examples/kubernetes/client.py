import os
import ssl

import httpx

import gearbox
from gearbox import CallRequest, ContentBlock, Message


def main() -> None:
    verify = ssl.create_default_context(cafile=os.environ["GBX_CA_FILE"])
    with gearbox.Client(
        os.environ["GBX_URL"],
        token=gearbox.token_file(os.environ["GBX_TOKEN_FILE"]),
        transport=httpx.HTTPTransport(verify=verify),
    ) as client:
        request = CallRequest(
            model={"alias": "chat"},
            messages=[
                Message(
                    role="user",
                    content=[ContentBlock(type="text", text="Reply with one short sentence.")],
                )
            ],
        )
        try:
            result = client.run(request)
        except gearbox.GearboxError as error:
            print(f"{error.problem_type} ({error.status}): {error.detail}")
            raise SystemExit(1) from error

        if result.call.state != "succeeded":
            print(f"call ended {result.call.state}: {result.call.error}")
            raise SystemExit(1)
        for block in result.call.content or []:
            if block.type == "text" and block.text is not None:
                print(block.text)
        print(f"charge: {result.call.charge} micro-USD")


if __name__ == "__main__":
    main()
